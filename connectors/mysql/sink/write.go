package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"hash/crc32"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// Apply validates the batch against the run's write policy, then routes it:
// replace and append load into the table, upsert loads with REPLACE, merge
// applies the change stream in order.
func (t *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if t.db == nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: write before open")
	}
	tbl := t.tables[b.Resource]
	if tbl == nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: no schema ensured for resource %q", b.Resource)
	}
	switch opts.Policy.Capability.Mode {
	case filament.WriteReplace:
		policy := opts.Policy
		policy.Capability.AcceptsOps = []filament.Operation{filament.OpInsert}
		if err := policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("mysql sink: %w", err)
		}
		return t.write(ctx, tbl, b, false)
	case filament.WriteAppend:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("mysql sink: %w", err)
		}
		return t.write(ctx, tbl, b, false)
	case filament.WriteUpsert:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("mysql sink: %w", err)
		}
		return t.write(ctx, tbl, b, true)
	case filament.WriteMerge:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("mysql sink: %w", err)
		}
		return t.writeMerge(ctx, tbl, b)
	default:
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: write policy %q is not implemented", opts.Policy.Capability.Mode)
	}
}

// execer runs statements on one session: a connection or a transaction, so
// SHOW WARNINGS reads the statement just run.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// load streams rows [lo, hi) into the table, or with staged into its merge
// temp table along with each row's position and operation.
// LOCAL INFILE implies IGNORE: the server turns duplicate keys and bad values
// into skipped rows and coerced values with a warning, so the load checks the
// count of rows landed and the session's warnings and fails on either. Returns
// the rows loaded and payload bytes.
func (tbl *table) load(ctx context.Context, x execer, b *arrowbatch.Batch, lo, hi int, replace, staged bool, integrity *writeIntegrity) (int, int64, error) {
	rows := b.Rows()
	if int(rows.NumCols()) != len(tbl.idents) {
		return 0, 0, fmt.Errorf("mysql sink: %s seq %d has %d columns, table has %d", b.Resource, b.Seq, rows.NumCols(), len(tbl.idents))
	}
	target, idents, json := tbl.qualified, tbl.idents, tbl.json
	var ops func(int) rowmodel.Operation
	if staged {
		target, idents, json, ops = tbl.mergeTemp, tbl.mergeIdents, tbl.mergeJSON, b.Op
	}
	payload, expectedCRC := tbl.rows.encode(rows, lo, hi, ops)
	integrity.arrow = b.IntegrityCRC()
	integrity.encoded = crc32.Update(integrity.encoded, loadCRCTable, payload)
	name, done := register(payload)
	defer done()
	if err := verifyLoadChecksum(payload, expectedCRC); err != nil {
		return 0, 0, fmt.Errorf("mysql sink: verify load %s seq %d: %w", b.Resource, b.Seq, err)
	}
	res, err := x.ExecContext(ctx, loadSQL(name, target, idents, json, replace))
	if err != nil {
		return 0, 0, fmt.Errorf("mysql sink: load %s seq %d: %w", b.Resource, b.Seq, err)
	}
	if !replace { // with REPLACE a duplicate is the point and counts twice
		if n, err := res.RowsAffected(); err == nil && n != int64(hi-lo) {
			return 0, 0, fmt.Errorf("mysql sink: load %s seq %d: %d of %d rows landed (duplicate keys?)", b.Resource, b.Seq, n, hi-lo)
		}
	}
	if err := firstWarning(ctx, x); err != nil {
		return 0, 0, fmt.Errorf("mysql sink: load %s seq %d: %w", b.Resource, b.Seq, err)
	}
	return hi - lo, int64(len(payload)), nil
}

// firstWarning returns the session's first warning from the statement just run
// as an error, or nil when there is none.
func firstWarning(ctx context.Context, x execer) error {
	rows, err := x.QueryContext(ctx, "SHOW WARNINGS LIMIT 1")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return rows.Err()
	}
	var level, msg string
	var code int
	if err := rows.Scan(&level, &code, &msg); err != nil {
		return err
	}
	return fmt.Errorf("%s %d: %s", strings.ToLower(level), code, msg)
}

// write loads the whole batch; replace makes duplicate keys overwrite, the
// idempotent upsert an at-least-once resume relies on.
func (t *Sink) write(ctx context.Context, tbl *table, b *arrowbatch.Batch, replace bool) (filament.WriteReceipt, error) {
	if t.evolution != "" {
		return t.writeChecked(ctx, tbl, b, replace)
	}
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: write %s: %w", b.Resource, err)
	}
	defer func() { _ = conn.Close() }()
	var integrity writeIntegrity
	rows, nbytes, err := tbl.load(ctx, conn, b, 0, b.NumRows(), replace, false, &integrity)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}

// writeMerge applies a CDC batch, the last operation per key winning. The
// whole batch loads into the session's merge temp table with each row's
// position and operation, then one join delete removes the keys whose last row
// is a delete and one REPLACE … SELECT writes the others. Applying the rows in
// order gives the same table. One transaction on one connection (the temp
// table is per session) makes the batch atomic.
func (t *Sink) writeMerge(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	if tbl.mergeDeleteSQL == "" {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: merge on keyless resource %q", b.Resource)
	}
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: merge %s: %w", b.Resource, err)
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: begin merge %s: %w", b.Resource, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := t.validateTable(ctx, tx, tbl, b); err != nil {
		return filament.WriteReceipt{}, err
	}
	if _, err := tx.ExecContext(ctx, tbl.mergeTempSQL); err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: merge temp table %s: %w", b.Resource, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl.mergeTemp); err != nil { //nolint:gosec // identifier backtick-quoted via quoteIdent
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: clear merge stage %s: %w", b.Resource, err)
	}
	var integrity writeIntegrity
	rows, nbytes, err := tbl.load(ctx, tx, b, 0, b.NumRows(), false, true, &integrity)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	for _, step := range []struct{ name, sql string }{{"delete", tbl.mergeDeleteSQL}, {"upsert", tbl.mergeUpsertSQL}} {
		if _, err := tx.ExecContext(ctx, step.sql); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("mysql sink: merge %s %s seq %d: %w", step.name, b.Resource, b.Seq, err)
		}
		if err := firstWarning(ctx, tx); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("mysql sink: merge %s %s seq %d: %w", step.name, b.Resource, b.Seq, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: commit merge %s seq %d: %w", b.Resource, b.Seq, err)
	}
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}

type writeIntegrity struct {
	arrow   uint32
	encoded uint32
}

func (t *Sink) receipt(b *arrowbatch.Batch, rows int, nbytes int64, integrity writeIntegrity) filament.WriteReceipt {
	return filament.WriteReceipt{
		URI:        fmt.Sprintf("mysql://%s.%s", t.database, b.Resource),
		Bytes:      nbytes,
		Rows:       rows,
		WriteCRC:   integrity.arrow,
		EncodedCRC: &integrity.encoded,
	}
}

func (t *Sink) writeChecked(ctx context.Context, tbl *table, b *arrowbatch.Batch, replace bool) (filament.WriteReceipt, error) {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := t.validateTable(ctx, tx, tbl, b); err != nil {
		return filament.WriteReceipt{}, err
	}
	var integrity writeIntegrity
	rows, nbytes, err := tbl.load(ctx, tx, b, 0, b.NumRows(), replace, false, &integrity)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return filament.WriteReceipt{}, err
	}
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}
