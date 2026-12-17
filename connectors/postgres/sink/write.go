package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

// Apply validates the batch against the run's write policy, then routes it: replace
// and append COPY into the table, upsert folds through a temp table, merge applies
// the change stream in order.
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

// copierFor keeps only the last renderer. Fitted batches can each have a
// distinct schema pointer even when all their column types match.
func (tbl *table) copierFor(rows arrow.RecordBatch) (*copier, error) {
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
	if tbl.copySchema != nil && tbl.copySchema.Equal(schema) {
		return tbl.copier, nil
	}
	idx := make([]int, schema.NumFields())
	for i := range idx {
		idx[i] = i
	}
	c := newCopier(schema, idx, tbl.types)
	tbl.copySchema, tbl.copier = schema, c
	return c, nil
}

// write COPYs the whole batch into the table.
func (t *Sink) write(ctx context.Context, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	rows := b.Rows()
	c, err := tbl.copierFor(rows)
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
	c, err := tbl.copierFor(rows)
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
// The whole batch COPYs into the merge temp table with each row's position and
// operation, and one statement folds it: the last row per key decides, a
// delete removes the key and anything else upserts it. Applying the rows in
// order gives the same table.
func (t *Sink) mergeInTransaction(ctx context.Context, tx pgx.Tx, tbl *table, b *arrowbatch.Batch) (filament.WriteReceipt, error) {
	if tbl.mergeSQL == "" {
		return filament.WriteReceipt{}, fmt.Errorf("postgres sink: merge on keyless resource %q", b.Resource)
	}
	if _, err := tx.Exec(ctx, tbl.mergeTempSQL); err != nil {
		return filament.WriteReceipt{}, copyError("merge temp table", b.Resource, b.Seq, err)
	}
	rows := b.Rows()
	c, err := tbl.copierFor(rows)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	n := b.NumRows()
	payload, expectedCRC := c.encode(rows, 0, n, true, b.Op)
	integrity := writeIntegrity{arrow: b.IntegrityCRC()}
	integrity.encoded = crc32.Update(integrity.encoded, copyCRCTable, payload)
	if err := verifyCopyChecksum(payload, expectedCRC); err != nil {
		return filament.WriteReceipt{}, copyError("verify copy", b.Resource, b.Seq, err)
	}
	idents := append(append(make([]string, 0, len(tbl.idents)+2), tbl.idents...), "_ord", "_op")
	if _, err := tx.Conn().PgConn().CopyFrom(ctx, bytes.NewReader(payload), c.sql(tbl.mergeTemp, idents)); err != nil {
		return filament.WriteReceipt{}, copyError("copy", b.Resource, b.Seq, err)
	}
	if _, err := tx.Exec(ctx, tbl.mergeSQL); err != nil {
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
