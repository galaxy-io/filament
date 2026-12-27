package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"hash/crc32"
	"slices"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/internal/sqlfold"
	"github.com/galaxy-io/filament/rowmodel"
)

// Apply validates the batch against the run's write policy, then routes it:
// replace and append load into the table, upsert loads with REPLACE, merge
// applies the change stream in order. Under isolation a failure confined to
// the batch's table is returned as a *filament.ResourceError and blocks only
// that table; any other failure ends the session.
func (t *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (receipt filament.WriteReceipt, result error) {
	if !t.isolate {
		return t.apply(ctx, b, opts)
	}
	defer func() { result = t.settleApply(b.Resource, result) }()
	if err := t.lifecycle.CheckApplyResource(b.Resource); err != nil {
		return filament.WriteReceipt{}, err
	}
	return t.apply(ctx, b, opts)
}

func (t *Sink) apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if t.db == nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: write before open")
	}
	tbl := t.tables[b.Resource]
	if tbl == nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: no schema ensured for resource %q", b.Resource)
	}
	switch opts.Policy.Capability.Mode {
	case filament.WriteReplace, filament.WriteAppend:
		if err := sinkstate.ValidateBatch(t.Name(), opts.Policy, b, t.isolate); err != nil {
			return filament.WriteReceipt{}, err
		}
		return t.write(ctx, tbl, b, false)
	case filament.WriteUpsert:
		if err := sinkstate.ValidateBatch(t.Name(), opts.Policy, b, t.isolate); err != nil {
			return filament.WriteReceipt{}, err
		}
		return t.write(ctx, tbl, b, true)
	case filament.WriteMerge:
		if err := sinkstate.ValidateBatch(t.Name(), opts.Policy, b, t.isolate); err != nil {
			return filament.WriteReceipt{}, err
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

// load streams the rows sel picks, or every row when sel is nil, into the
// table, or with staged into its merge temp table along with each row's
// position and operation.
// LOCAL INFILE implies IGNORE: the server turns duplicate keys and bad values
// into skipped rows and coerced values with a warning, so the load checks the
// count of rows landed and the session's warnings and fails on either. Returns
// the rows loaded and payload bytes.
func (tbl *table) load(ctx context.Context, x execer, b *arrowbatch.Batch, sel []int, replace, staged bool, integrity *writeIntegrity) (int, int64, error) {
	rows := b.Rows()
	if int(rows.NumCols()) != len(tbl.idents) {
		return 0, 0, fmt.Errorf("mysql sink: %s seq %d has %d columns, table has %d", b.Resource, b.Seq, rows.NumCols(), len(tbl.idents))
	}
	target, idents, json := tbl.qualified, tbl.idents, tbl.json
	var ops func(int) rowmodel.Operation
	if staged {
		target, idents, json, ops = tbl.mergeTemp, tbl.mergeIdents, tbl.mergeJSON, b.Op
	}
	n := b.NumRows()
	if sel != nil {
		n = len(sel)
	}
	renderer := tbl.rows
	if staged && b.HasPartialUpdates() {
		local := *renderer
		local.partial = b
		renderer = &local
		idents = append(slices.Clone(idents), tbl.mask)
	}
	payload, expectedCRC := renderer.encode(rows, sel, ops)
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
		if landed, err := res.RowsAffected(); err == nil && landed != int64(n) {
			return 0, 0, &rowsSkipped{fmt.Sprintf("mysql sink: load %s seq %d: %d of %d rows landed (duplicate keys?)", b.Resource, b.Seq, landed, n)}
		}
	}
	if err := firstWarning(ctx, x); err != nil {
		return 0, 0, fmt.Errorf("mysql sink: load %s seq %d: %w", b.Resource, b.Seq, err)
	}
	return n, int64(len(payload)), nil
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
	var code uint16
	if err := rows.Scan(&level, &code, &msg); err != nil {
		return err
	}
	return &loadWarning{level: strings.ToLower(level), code: code, msg: msg}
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
	rows, nbytes, err := tbl.load(ctx, conn, b, nil, replace, false, &integrity)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}

// writeMerge applies a CDC batch, the last operation per key winning, in one
// transaction on one connection (the merge temp table is per session), which
// makes the batch atomic. Applying the rows in order gives the same table.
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
	var integrity writeIntegrity
	var nbytes int64
	if tbl.exactKeys && !b.HasPartialUpdates() {
		nbytes, err = tbl.mergeDirect(ctx, tx, b, &integrity)
	} else {
		nbytes, err = tbl.mergeFold(ctx, tx, b, &integrity)
	}
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("mysql sink: commit merge %s seq %d: %w", b.Resource, b.Seq, err)
	}
	rows := b.NumRows()
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}

// mergeDirect applies a batch whose key columns compare exactly in Go as they
// do in MySQL. It finds each key's last row, stages the keys whose last row is
// a delete and removes them with a join delete, then loads every other key's
// last row straight into the table with LOAD DATA … REPLACE. The two sets of
// keys are disjoint, so the order of the steps does not matter. Skipping the
// fold through the temp table makes this about twice as fast.
func (tbl *table) mergeDirect(ctx context.Context, tx *sql.Tx, b *arrowbatch.Batch, integrity *writeIntegrity) (int64, error) {
	deletes, upserts := tbl.lastRows(b)
	var nbytes int64
	if len(deletes) > 0 {
		if err := tbl.stage(ctx, tx, b); err != nil {
			return 0, err
		}
		_, n, err := tbl.load(ctx, tx, b, deletes, false, true, integrity)
		if err != nil {
			return 0, err
		}
		nbytes += n
		if err := tbl.exec(ctx, tx, b, "delete", tbl.directDeleteSQL); err != nil {
			return 0, err
		}
	}
	if len(upserts) > 0 {
		_, n, err := tbl.load(ctx, tx, b, upserts, true, false, integrity)
		if err != nil {
			return 0, err
		}
		nbytes += n
	}
	return nbytes, nil
}

// mergeFold applies a batch by loading it whole into the merge temp table with
// each row's position and operation, then a join delete removes the keys whose
// last row is a delete and one REPLACE … SELECT writes the others, both
// picking each key's last row by the table's own key equality.
func (tbl *table) mergeFold(ctx context.Context, tx *sql.Tx, b *arrowbatch.Batch, integrity *writeIntegrity) (int64, error) {
	if err := tbl.stage(ctx, tx, b); err != nil {
		return 0, err
	}
	_, nbytes, err := tbl.load(ctx, tx, b, nil, false, true, integrity)
	if err != nil {
		return 0, err
	}
	if b.HasPartialUpdates() {
		// MySQL permits only one reference to a temporary table per statement.
		// Materialize before REPLACE, which would otherwise discard inherited fields.
		const folded = "`_filament_resolved`"
		plan := sqlfold.Plan{Stage: tbl.mergeTemp, Target: tbl.qualified, Columns: tbl.idents, Op: mergeOp, Ord: mergeOrd, Mask: tbl.mask}
		for _, i := range tbl.keyIdx {
			plan.Keys = append(plan.Keys, tbl.idents[i])
		}
		plan.Fields.Add(b)
		if _, err := tx.ExecContext(ctx, "DROP TEMPORARY TABLE IF EXISTS "+folded); err != nil {
			return 0, err
		}
		if err := tbl.exec(ctx, tx, b, "resolve", "CREATE TEMPORARY TABLE "+folded+" AS "+plan.Query()); err != nil {
			return 0, err
		}
		var invalid int64
		if err := tx.QueryRowContext(ctx, plan.Check(folded)).Scan(&invalid); err != nil {
			return 0, err
		}
		if invalid != 0 {
			return 0, fmt.Errorf("mysql %s: %w", b.Resource, sqlfold.ErrBase)
		}
		resolved := *tbl
		resolved.mergeTemp = folded
		resolved.prepareFold()
		tbl = &resolved
	}
	if err := tbl.exec(ctx, tx, b, "delete", tbl.mergeDeleteSQL); err != nil {
		return 0, err
	}
	if err := tbl.exec(ctx, tx, b, "upsert", tbl.mergeUpsertSQL); err != nil {
		return 0, err
	}
	if b.HasPartialUpdates() {
		if _, err := tx.ExecContext(ctx, "DROP TEMPORARY TABLE "+tbl.mergeTemp); err != nil {
			return 0, err
		}
	}
	return nbytes, nil
}

// stage creates the session's merge temp table when missing and empties it.
func (tbl *table) stage(ctx context.Context, tx *sql.Tx, b *arrowbatch.Batch) error {
	if _, err := tx.ExecContext(ctx, tbl.mergeTempSQL); err != nil {
		return fmt.Errorf("mysql sink: merge temp table %s: %w", b.Resource, err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl.mergeTemp); err != nil { //nolint:gosec // identifier backtick-quoted via quoteIdent
		return fmt.Errorf("mysql sink: clear merge stage %s: %w", b.Resource, err)
	}
	return nil
}

// exec runs one merge statement and fails on any warning it raised.
func (tbl *table) exec(ctx context.Context, tx *sql.Tx, b *arrowbatch.Batch, step, query string) error {
	if _, err := tx.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("mysql sink: merge %s %s seq %d: %w", step, b.Resource, b.Seq, err)
	}
	if err := firstWarning(ctx, tx); err != nil {
		return fmt.Errorf("mysql sink: merge %s %s seq %d: %w", step, b.Resource, b.Seq, err)
	}
	return nil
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
	rows, nbytes, err := tbl.load(ctx, tx, b, nil, replace, false, &integrity)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return filament.WriteReceipt{}, err
	}
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}
