package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

var (
	_ filament.RowQuarantineSink        = (*Sink)(nil)
	_ filament.RowQuarantineSummarySink = (*Sink)(nil)
)

// ValidateRows detects strings PostgreSQL cannot accept through COPY. Database
// constraints, domains, and COPY failures remain ordinary write failures.
func (t *Sink) ValidateRows(ctx context.Context, destination string, b *arrowbatch.Batch, _ filament.WritePolicy) ([]filament.RowRejection, error) {
	tbl := t.tableFor(destination)
	if tbl == nil {
		return nil, fmt.Errorf("postgres sink: no schema ensured for resource %q", destination)
	}
	rows := b.Rows()
	if _, err := tbl.copierFor(rows); err != nil {
		return nil, err
	}
	type textColumn struct {
		name   string
		values *array.String
	}
	var textColumns []textColumn
	for i, col := range rows.Columns() {
		if values, ok := col.(*array.String); ok {
			textColumns = append(textColumns, textColumn{name: rows.Schema().Field(i).Name, values: values})
		}
	}
	if len(textColumns) == 0 {
		return nil, nil
	}
	var rejected []filament.RowRejection
	for i := range b.NumRows() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, col := range textColumns {
			if col.values.IsNull(i) {
				continue
			}
			value := col.values.Value(i)
			if strings.IndexByte(value, 0) >= 0 || !utf8.ValidString(value) {
				rejected = append(rejected, filament.RowRejection{
					Index: i, Column: col.name, Reason: "invalid_text",
					Message: "PostgreSQL text input requires valid UTF-8 without zero bytes",
				})
				break
			}
		}
	}
	return rejected, nil
}

// WriteQuarantine commits quarantined rows before the pipeline publishes any
// progress for the corresponding batch. A retry preserves the first entry.
func (t *Sink) WriteQuarantine(ctx context.Context, entries []filament.QuarantineEntry) ([]bool, error) {
	if err := t.session.lifecycle.CheckApply(); err != nil {
		return nil, err
	}
	qualified := pgx.Identifier{t.schema, filament.QuarantineTable}.Sanitize()
	t.quarantineOnce.Do(func() {
		t.quarantineErr = pgx.BeginFunc(ctx, t.pool, func(tx pgx.Tx) error {
			// Concurrent first writes from different workers share the same table.
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", qualified); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+qualified+` (
				id text PRIMARY KEY, run_id text NOT NULL, resource text NOT NULL,
				quarantined_at timestamptz NOT NULL, operation text NOT NULL,
				primary_key_json text NOT NULL, column_name text NOT NULL,
				error_type text NOT NULL, error_message text NOT NULL, row_json text NOT NULL
			)`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "CREATE INDEX IF NOT EXISTS _filament_quarantine_run_id_idx ON "+qualified+" (run_id)")
			return err
		})
	})
	if t.quarantineErr != nil {
		return nil, quarantineTableError(ctx, "write", t.quarantineErr)
	}
	inserted := make([]bool, len(entries))
	err := pgx.BeginFunc(ctx, t.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
			return err
		}
		var batch pgx.Batch
		query := "INSERT INTO " + qualified + ` (id, run_id, resource, quarantined_at, operation,
			primary_key_json, column_name, error_type, error_message, row_json)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (id) DO NOTHING`
		for i, e := range entries {
			batch.Queue(query, e.ID, string(e.RunID), e.Resource, e.At, e.Operation, e.KeyJSON, e.Column, e.Reason, e.Message, e.RowJSON).
				Exec(func(tag pgconn.CommandTag) error {
					inserted[i] = tag.RowsAffected() == 1
					return nil
				})
		}
		return tx.SendBatch(ctx, &batch).Close()
	})
	if err != nil {
		return nil, quarantineTableError(ctx, "write", err)
	}
	return inserted, nil
}

// SummarizeQuarantine counts stored IDs for this run, including apply-durable
// writes from partial attempts. A successful read returns an empty slice when
// this run has no stored entries.
func (t *Sink) SummarizeQuarantine(ctx context.Context, run filament.RunID) ([]filament.RowQuarantineSummary, error) {
	if t.pool == nil {
		return nil, fmt.Errorf("postgres sink: quarantine summary before open")
	}
	qualified := pgx.Identifier{t.schema, filament.QuarantineTable}.Sanitize()
	var exists bool
	if err := t.pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", qualified).Scan(&exists); err != nil {
		return nil, quarantineTableError(ctx, "read", err)
	}
	if !exists {
		return []filament.RowQuarantineSummary{}, nil
	}
	rows, err := t.pool.Query(ctx, "SELECT resource, error_type, count(*) FROM "+qualified+
		" WHERE run_id = $1 GROUP BY resource, error_type ORDER BY resource, error_type", string(run))
	if err != nil {
		return nil, quarantineTableError(ctx, "read", err)
	}
	defer rows.Close()
	totals := []filament.RowQuarantineSummary{}
	for rows.Next() {
		var summary filament.RowQuarantineSummary
		if err := rows.Scan(&summary.Resource, &summary.Reason, &summary.Records); err != nil {
			return nil, quarantineTableError(ctx, "read", err)
		}
		totals = append(totals, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, quarantineTableError(ctx, "read", err)
	}
	return totals, nil
}

func quarantineTableError(ctx context.Context, action string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("postgres sink: %s quarantine table failed (SQLSTATE %s)", action, pgErr.Code)
	}
	return fmt.Errorf("postgres sink: %s quarantine table failed", action)
}
