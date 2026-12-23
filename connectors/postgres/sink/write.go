package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/sqlfold"
)

// Apply stages replacements, appends directly, folds upserts through a temp
// table or merges the change stream in order according to the write policy.
func (t *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (receipt filament.WriteReceipt, result error) {
	defer func() {
		if result == nil {
			return
		}
		var local *filament.ResourceError
		if t.IsolatesResources() && errors.As(result, &local) && local.Resource == b.Resource {
			result = t.session.lifecycle.FailResource(b.Resource, result)
			return
		}
		t.session.lifecycle.Fail(result)
	}()
	if err := t.session.lifecycle.CheckApplyResource(b.Resource); err != nil {
		return filament.WriteReceipt{}, err
	}
	if t.transactionalWrites {
		t.writeMu.Lock()
		defer t.writeMu.Unlock()
		return t.applyWrite(ctx, b, opts)
	}

	if t.pool == nil {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: write before open")
	}
	tbl := t.tableFor(b.Resource)
	if tbl == nil {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: no schema ensured for resource %q", b.Resource)
	}
	if t.modeFor(b.Resource) != opts.Policy.Capability.Mode {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: write mode changed for resource %q", b.Resource)
	}
	switch opts.Policy.Capability.Mode {
	case filament.WriteReplace:
		policy := opts.Policy
		policy.Capability.AcceptsOps = []filament.Operation{filament.OpInsert}
		if err := policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, &filament.ResourceError{Resource: b.Resource, Err: err}
		}
		return t.stageReplacement(ctx, tbl, b)
	case filament.WriteAppend:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("postgres sink: %w", err)
		}
		return t.write(ctx, tbl, b)
	case filament.WriteUpsert:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("postgres sink: %w", err)
		}
		return t.writeUpsert(ctx, tbl, b)
	case filament.WriteMerge:
		if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("postgres sink: %w", err)
		}
		return t.writeMerge(ctx, tbl, b)
	default:
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: write policy %q is not implemented", opts.Policy.Capability.Mode)
	}
}

// copierFor keeps only the last renderer per destination kind. Fitted
// batches can each have a distinct schema pointer even when all their column
// types match. direct marks a COPY into the destination table, or into a
// replacement stage built from its live types, which falls back to the text
// format when the live column types differ from the desired types. Temp
// table folds pass false, their temp tables carry the desired types. The
// two kinds keep separate renderers, so a binary renderer built for a temp
// fold is never reused for a direct write of the same schema.
func (tbl *table) copierFor(rows arrow.RecordBatch, direct bool) (*copier, error) {
	schema := rows.Schema()
	if tbl.input != nil && !tbl.input.Equal(schema) {
		return nil, blocked(tbl.model.Resource, "batch schema differs from the schema prepared for writing")
	}
	if schema.NumFields() != len(tbl.idents) || len(tbl.idents) != len(tbl.types) {
		return nil, fmt.Errorf("postgres sink: batch schema has %d columns but ensured COPY schema has %d", schema.NumFields(), len(tbl.types))
	}
	for i, field := range schema.Fields() {
		if (pgx.Identifier{field.Name}).Sanitize() != tbl.idents[i] {
			return nil, fmt.Errorf("postgres sink: batch column %d (%q) differs from ensured COPY column %s", i, field.Name, tbl.idents[i])
		}
	}
	tbl.mu.Lock()
	defer tbl.mu.Unlock()
	if direct {
		if tbl.directCopySchema != nil && tbl.directCopySchema.Equal(schema) {
			return tbl.directCopier, nil
		}
	} else if tbl.copySchema != nil && tbl.copySchema.Equal(schema) {
		return tbl.copier, nil
	}
	idx := make([]int, schema.NumFields())
	for i := range idx {
		idx[i] = i
	}
	c := newCopier(schema, idx, tbl.types, !direct || !tbl.directText)
	if direct {
		tbl.directCopySchema, tbl.directCopier = schema, c
	} else {
		tbl.copySchema, tbl.copier = schema, c
	}
	return c, nil
}

// write COPYs the whole batch into the table.
func (t *Sink) write(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	rows := b.Rows()
	c, err := tbl.copierFor(rows, true)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	payload, expectedCRC := c.encode(rows, 0, b.NumRows(), false, nil)
	integrity := writeIntegrity{arrow: b.IntegrityCRC()}
	conn, err := t.pool.Acquire(ctx)
	if err != nil {
		return filament.WriteReceipt{}, copyError("acquire", b.Resource, b.Seq, err)
	}
	defer conn.Release()
	var tx pgx.Tx
	if t.evolution != "" {
		tx, err = conn.Begin(ctx)
		if err != nil {
			return filament.WriteReceipt{}, err
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		if err := t.validateTable(ctx, tx, tbl); err != nil {
			return filament.WriteReceipt{}, err
		}
	}
	integrity.encoded = crc32.Update(integrity.encoded, copyCRCTable, payload)
	if err := verifyCopyChecksum(payload, expectedCRC); err != nil {
		return filament.WriteReceipt{}, copyError("verify copy", b.Resource, b.Seq, err)
	}
	tag, err := conn.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(payload), c.sql(tbl.qualified, tbl.idents))
	if err != nil {
		return filament.WriteReceipt{}, copyError("copy", b.Resource, b.Seq, err)
	}
	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return filament.WriteReceipt{}, err
		}
	}
	t.written.Add(tag.RowsAffected())
	return t.receipt(b, int(tag.RowsAffected()), int64(len(payload)), integrity), nil
}

// writeUpsert loads the batch into the connection's temp table and folds it into
// the destination by key, in one transaction.
func (t *Sink) writeUpsert(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	if tbl.upsertSQL == "" {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: upsert on keyless resource %q", b.Resource)
	}
	tx, err := t.pool.Begin(ctx)
	if err != nil {
		return filament.WriteReceipt{}, copyError("begin", b.Resource, b.Seq, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := t.validateTable(ctx, tx, tbl); err != nil {
		return filament.WriteReceipt{}, err
	}
	var integrity writeIntegrity
	rows, nbytes, err := t.upsertRange(ctx, tx, tbl, b, 0, b.NumRows(), &integrity)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return filament.WriteReceipt{}, copyError("commit", b.Resource, b.Seq, err)
	}
	t.written.Add(int64(rows))
	return t.receipt(b, rows, nbytes, integrity), nil
}

// upsertRange COPYs rows [lo, hi) into the temp table and folds them into the
// destination. Returns rows folded and payload bytes.
func (t *Sink) upsertRange(ctx context.Context, tx pgx.Tx, tbl *table, b *arrowbatch.Batch, lo, hi int, integrity *writeIntegrity) (int, int64, error) {
	if _, err := tx.Exec(ctx, tbl.tempSQL); err != nil {
		return 0, 0, copyError("temp table", b.Resource, b.Seq, err)
	}
	rows := b.Rows()
	c, err := tbl.copierFor(rows, false)
	if err != nil {
		return 0, 0, err
	}
	payload, expectedCRC := c.encode(rows, lo, hi, true, nil)
	integrity.arrow = b.IntegrityCRC()
	idents := append(append(make([]string, 0, len(tbl.idents)+1), tbl.idents...), "_ord")
	integrity.encoded = crc32.Update(integrity.encoded, copyCRCTable, payload)
	if err := verifyCopyChecksum(payload, expectedCRC); err != nil {
		return 0, 0, copyError("verify copy", b.Resource, b.Seq, err)
	}
	if _, err := tx.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(payload), c.sql(tbl.temp, idents)); err != nil {
		return 0, 0, copyError("copy", b.Resource, b.Seq, err)
	}
	if _, err := tx.Exec(ctx, tbl.upsertSQL); err != nil {
		return 0, 0, copyError("upsert", b.Resource, b.Seq, err)
	}
	return hi - lo, int64(len(payload)), nil
}

// writeMerge applies a batch of CDC rows, the last operation per key winning,
// in one database transaction that makes the batch atomic before its WAL
// checkpoint can be committed.
func (t *Sink) writeMerge(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	if tbl.upsertSQL == "" {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: merge on keyless resource %q", b.Resource)
	}
	tx, err := t.pool.Begin(ctx)
	if err != nil {
		return filament.WriteReceipt{}, copyError("begin merge", b.Resource, b.Seq, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := t.validateTable(ctx, tx, tbl); err != nil {
		return filament.WriteReceipt{}, err
	}

	r, err := t.mergeInTransaction(ctx, tx, tbl, b)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return filament.WriteReceipt{}, copyError("commit merge", b.Resource, b.Seq, err)
	}
	t.written.Add(int64(r.Rows))
	return r, nil
}

// mergeInTransaction shares CDC application between batch and epoch commits.
// COPY includes each row's operation and position. Resolve partial rows
// before applying the existing last-row-per-key merge.
func (t *Sink) mergeInTransaction(ctx context.Context, tx pgx.Tx, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	if tbl.mergeSQL == "" {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: merge on keyless resource %q", b.Resource)
	}
	stage, ddl := tbl.mergeTemp, tbl.mergeTempSQL
	var plan sqlfold.Plan
	if b.HasPartialUpdates() {
		stage = tbl.partialTemp
		mask := pgx.Identifier{sqlfold.BatchMaskName(b)}.Sanitize()
		ddl = mergeTempSQL(stage, append(slices.Clone(tbl.idents), mask), append(slices.Clone(tbl.types), "text"))
		plan = sqlfold.Plan{Stage: stage, Target: tbl.qualified, Op: "_op", Ord: "_ord", Mask: mask, Columns: tbl.idents, Keys: pick(tbl.idents, tbl.keyIdx)}
		plan.Fields.Add(b)
	}
	if _, err := tx.Exec(ctx, ddl); err != nil {
		return filament.WriteReceipt{}, copyError("merge temp table", b.Resource, b.Seq, err)
	}
	rows := b.Rows()
	c, err := tbl.copierFor(rows, false)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	n := b.NumRows()
	if b.HasPartialUpdates() {
		local := *c
		local.partial = b
		c = &local
	}
	payload, expectedCRC := c.encode(rows, 0, n, true, b.Op)
	integrity := writeIntegrity{arrow: b.IntegrityCRC()}
	integrity.encoded = crc32.Update(integrity.encoded, copyCRCTable, payload)
	if err := verifyCopyChecksum(payload, expectedCRC); err != nil {
		return filament.WriteReceipt{}, copyError("verify copy", b.Resource, b.Seq, err)
	}
	idents := append(append(make([]string, 0, len(tbl.idents)+2), tbl.idents...), "_ord", "_op")
	if b.HasPartialUpdates() {
		idents = append(idents, plan.Mask)
	}
	if _, err := tx.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(payload), c.sql(stage, idents)); err != nil {
		return filament.WriteReceipt{}, copyError("copy", b.Resource, b.Seq, err)
	}
	statement := tbl.mergeSQL
	if b.HasPartialUpdates() {
		const folded = "_filament_resolved"
		if _, err := tx.Exec(ctx, "CREATE TEMP TABLE "+folded+" ON COMMIT DROP AS "+plan.Query()); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("postgres resolve %s: %w", b.Resource, err)
		}
		var invalid int64
		if err := tx.QueryRow(ctx, plan.Check(folded)).Scan(&invalid); err != nil {
			return filament.WriteReceipt{}, err
		}
		if invalid != 0 {
			return filament.WriteReceipt{}, fmt.Errorf("postgres %s: %w", b.Resource, sqlfold.ErrBase)
		}
		statement = mergeFrom(tbl, folded) + "; DROP TABLE " + folded
	}
	if _, err := tx.Exec(ctx, statement); err != nil {
		return filament.WriteReceipt{}, copyError("merge", b.Resource, b.Seq, err)
	}
	return t.receipt(b, n, int64(len(payload)), integrity), nil
}

type writeIntegrity struct {
	arrow   uint32
	encoded uint32
}

func (t *Sink) receipt(b *arrowbatch.Batch, rows int, nbytes int64, integrity writeIntegrity) filament.WriteReceipt {
	return filament.WriteReceipt{
		URI:        fmt.Sprintf("postgres://%s.%s", t.schema, b.Resource),
		Bytes:      nbytes,
		Rows:       rows,
		WriteCRC:   integrity.arrow,
		EncodedCRC: &integrity.encoded,
	}
}
