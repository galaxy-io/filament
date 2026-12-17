package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// A bounded write uses one private transaction for all replacements. No
// destination needs to stay locked while the source is being read.
type replacementWrite struct {
	tx     pgx.Tx
	tables map[string]*replacement
	next   int
}

type replacement struct {
	target *table
	stage  string
	rows   int64
}

// IsolatesResources permits resource failures during a bounded snapshot.
// Append and key-based batch writes are already durable. Transactional
// epochs, on the other hand, must be aborted as a unit.
func (t *Sink) IsolatesResources() bool {
	return !t.transactionalWrites && t.replacements.tables != nil
}

// AbortResource runs after Apply has drained. Excluding a failed destination
// from publication also protects it when the very first batch was rejected.
func (t *Sink) AbortResource(_ context.Context, resource string) error {
	if !t.IsolatesResources() {
		return errors.New("postgres sink: resource isolation unavailable")
	}
	if err := t.session.lifecycle.CheckApply(); err != nil {
		return err
	}
	delete(t.replacements.tables, resource)
	return nil
}

func (w *replacementWrite) rollback(ctx context.Context) error {
	clear(w.tables)
	if w.tx == nil {
		return nil
	}
	err := w.tx.Rollback(ctx)
	w.tx = nil
	if errors.Is(err, pgx.ErrTxClosed) {
		return nil
	}
	return err
}

func (t *Sink) replacementTx(ctx context.Context) (pgx.Tx, error) {
	w := &t.replacements
	if w.tx == nil {
		tx, err := t.pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		w.tx = tx
	}
	return w.tx, nil
}

func (t *Sink) stageReplacement(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	c, err := tbl.copierFor(b.Rows())
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	payload, crc := c.encode(b.Rows(), 0, b.NumRows(), false, nil)
	if err := verifyCopyChecksum(payload, crc); err != nil {
		return filament.WriteReceipt{}, copyError("verify copy", b.Resource, b.Seq, err)
	}

	// Encoding remains parallel. Only the temporary table COPYs share a connection.
	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	r := t.replacements.tables[b.Resource]
	if r == nil || r.target != tbl {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: replacement not prepared for %q", b.Resource)
	}
	tx, err := t.replacementTx(ctx)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if r.stage == "" {
		t.replacements.next++
		r.stage = fmt.Sprintf("pg_temp.filament_replace_%d", t.replacements.next)
		if err := r.createStage(ctx, tx); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("stage %q: %w", b.Resource, err)
		}
	}
	tag, err := tx.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(payload), c.sql(r.stage, tbl.idents))
	if err != nil {
		return filament.WriteReceipt{}, copyError("stage copy", b.Resource, b.Seq, err)
	}
	if tag.RowsAffected() != int64(b.NumRows()) {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: staged row count mismatch for %q", b.Resource)
	}
	r.rows += tag.RowsAffected()
	return t.receipt(b, b.NumRows(), int64(len(payload)), writeIntegrity{arrow: b.IntegrityCRC(), encoded: crc}), nil
}

// Use the physical types of existing columns, including enums and arrays.
// Only replicate selected columns, so defaults and triggers run at publication.
func (r *replacement) createStage(ctx context.Context, tx pgx.Tx) error {
	tbl := r.target
	columns := make([]string, len(tbl.idents))
	for i, id := range tbl.idents {
		columns[i] = id + " " + tbl.types[i]
	}
	if len(tbl.addColumns) > 0 {
		rows, err := tx.Query(ctx, `SELECT attname, pg_catalog.format_type(atttypid,atttypmod)
 FROM pg_catalog.pg_attribute WHERE attrelid=$1::regclass AND attnum>0 AND NOT attisdropped`, tbl.qualified)
		if err != nil {
			return err
		}
		defer rows.Close()
		live := make(map[string]string)
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				return err
			}
			live[pgx.Identifier{name}.Sanitize()] = typ
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for i, id := range tbl.idents {
			if typ, ok := live[id]; ok {
				columns[i] = id + " " + typ
			}
		}
	}
	_, err := tx.Exec(ctx, "CREATE TEMP TABLE "+r.stage+" ("+strings.Join(columns, ", ")+") ON COMMIT DROP")
	return err
}

func (t *Sink) commitReplacements(ctx context.Context) error {
	w := &t.replacements
	if len(w.tables) == 0 {
		return w.rollback(ctx)
	}
	tx, err := t.replacementTx(ctx)
	if err != nil {
		return err
	}
	// Lock in deterministic order. A failure publishing any table rolls back
	// every truncation, including those of intentionally empty sources.
	for _, name := range slices.Sorted(maps.Keys(w.tables)) {
		if err := t.publishReplacement(ctx, tx, w.tables[name]); err != nil {
			return fmt.Errorf("publish replacement %q: %w", name, err)
		}
	}
	err = tx.Commit(ctx)
	w.tx = nil
	clear(w.tables)
	return err
}

func (t *Sink) publishReplacement(ctx context.Context, tx pgx.Tx, r *replacement) error {
	tbl := r.target
	if _, err := tx.Exec(ctx, "LOCK TABLE "+tbl.qualified+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	if err := t.validateTable(ctx, tx, tbl); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "TRUNCATE "+tbl.qualified); err != nil {
		return err
	}
	if len(tbl.addColumns) > 0 {
		if _, err := tx.Exec(ctx, "ALTER TABLE "+tbl.qualified+" ADD COLUMN IF NOT EXISTS "+strings.Join(tbl.addColumns, ", ADD COLUMN IF NOT EXISTS ")); err != nil {
			return err
		}
	}
	if r.stage == "" {
		return nil
	}
	columns := strings.Join(tbl.idents, ", ")
	tag, err := tx.Exec(ctx, "INSERT INTO "+tbl.qualified+" ("+columns+") SELECT "+columns+" FROM "+r.stage)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != r.rows {
		return fmt.Errorf("published %d of %d staged rows", tag.RowsAffected(), r.rows)
	}
	return nil
}
