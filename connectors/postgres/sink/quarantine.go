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

var _ filament.RowQuarantineSink = (*Sink)(nil)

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
func (t *Sink) WriteQuarantine(ctx context.Context, entries []filament.QuarantineEntry) error {
	if err := t.session.lifecycle.CheckApply(); err != nil {
		return err
	}
	qualified := pgx.Identifier{t.schema, filament.QuarantineTable}.Sanitize()
	t.quarantineOnce.Do(func() {
		t.quarantineErr = pgx.BeginFunc(ctx, t.pool, func(tx pgx.Tx) error {
			// Concurrent first writes from different workers share the same table.
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", qualified); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS "+qualified+` (
				id text PRIMARY KEY, run_id text NOT NULL, resource text NOT NULL,
				quarantined_at timestamptz NOT NULL, operation text NOT NULL,
				primary_key_json text NOT NULL, column_name text NOT NULL,
				error_type text NOT NULL, error_message text NOT NULL, row_json text NOT NULL
			)`)
			return err
		})
	})
	if t.quarantineErr != nil {
		return quarantineWriteError(ctx, t.quarantineErr)
	}
	err := pgx.BeginFunc(ctx, t.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
			return err
		}
		var batch pgx.Batch
		query := "INSERT INTO " + qualified + ` (id, run_id, resource, quarantined_at, operation,
			primary_key_json, column_name, error_type, error_message, row_json)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT (id) DO NOTHING`
		for _, e := range entries {
			batch.Queue(query, e.ID, string(e.RunID), e.Resource, e.At, e.Operation, e.KeyJSON, e.Column, e.Reason, e.Message, e.RowJSON)
		}
		return tx.SendBatch(ctx, &batch).Close()
	})
	if err != nil {
		return quarantineWriteError(ctx, err)
	}
	return nil
}

func quarantineWriteError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return fmt.Errorf("postgres sink: write quarantine table failed (SQLSTATE %s)", pgErr.Code)
	}
	return fmt.Errorf("postgres sink: write quarantine table failed")
}
