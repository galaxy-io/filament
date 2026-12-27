package iceberg

import (
	"context"
	"fmt"
	"iter"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	iceberg "github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/table"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

// Apply validates the batch against the run's write policy and buffers it
// for the resource's table, retaining its rows until commit (or spilling them).
func (s *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	return s.applyWrite(ctx, b, opts)
}

func (s *Sink) applyBatch(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	s.mu.Lock()
	it := s.tables[b.Resource]
	if it == nil {
		s.mu.Unlock()
		return filament.WriteReceipt{}, fmt.Errorf("iceberg sink: no schema ensured for resource %q", b.Resource)
	}
	policy := opts.Policy
	if len(policy.Keys) == 0 {
		policy.Keys = append([]string(nil), it.primaryKey...)
	}
	if policy.Capability.RequiresPK && len(policy.Keys) == 0 {
		s.mu.Unlock()
		return filament.WriteReceipt{}, fmt.Errorf("iceberg sink: write policy %q requires primary key for resource %q", policy.Capability.Mode, b.Resource)
	}
	st := s.active
	cat := s.cat
	groupBytes := s.fileGroupBytes
	s.mu.Unlock()

	if err := policy.ValidateBatch(b.Resource, b); err != nil {
		return filament.WriteReceipt{}, tableFault{fmt.Errorf("iceberg sink: %w", err)}
	}
	if b.HasPartialUpdates() && (policy.Capability.Mode != filament.WriteMerge || opts.KnownNewKeys || len(policy.Keys) == 0) {
		return filament.WriteReceipt{}, fmt.Errorf("iceberg sink: partial updates require keyed merge")
	}
	nbytes := b.Bytes()

	rb := st.buffer(b.Resource)
	rb.mu.Lock()
	defer rb.mu.Unlock()
	if err := rb.setPolicy(policy); err != nil {
		return filament.WriteReceipt{}, fmt.Errorf("iceberg sink: buffer %s: %w", b.Resource, err)
	}
	landing := ""
	if opts.KnownNewKeys {
		landing = opts.Landing
	}
	ident := it.tbl.Identifier()
	files := func() *streamedFiles { return newStreamedFiles(cat, ident, groupBytes) }
	skip, err := rb.replay.observe(it.tbl, b.Last.Position)
	if err != nil {
		return filament.WriteReceipt{}, err
	}
	if !skip {
		if err := rb.add(ctx, b, nbytes, landing, files); err != nil {
			return filament.WriteReceipt{}, fmt.Errorf("iceberg sink: buffer %s: %w", b.Resource, err)
		}
	}
	return filament.WriteReceipt{
		URI:      it.tbl.Location(),
		Bytes:    nbytes,
		Rows:     b.NumRows(),
		WriteCRC: b.IntegrityCRC(),
	}, nil
}

// writeBuffer streams a resource buffer into the Iceberg table in one
// transaction, one batch at a time. It reloads the table from the catalog
// first: a credential-vending catalog issues storage tokens with a TTL at load
// time, and a buffered run can outlive them by commit.
func (s *Sink) writeBuffer(ctx context.Context, it *iceTable, rb *recordBuf, mode writeMode) error {
	s.mu.Lock()
	cat := s.cat
	s.mu.Unlock()
	tbl, err := cat.LoadTable(ctx, it.tbl.Identifier())
	if err != nil {
		return fmt.Errorf("reload table: %w", err)
	}
	if err := rb.replay.validate(tbl); err != nil {
		return err
	}
	if rb.replay.next.Baseline != "" && rb.count == 0 {
		return nil
	}
	it.tbl = tbl
	it.schema = tbl.Schema()

	var updated *table.Table
	switch mode {
	case writeModeUpsert, writeModeDelete, writeModeMerge:
		arrowSchema, err := table.SchemaToArrowSchema(it.schema, nil, false, false)
		if err != nil {
			return fmt.Errorf("build arrow schema: %w", err)
		}
		if err := rb.emptyFirst(ctx, it); err != nil {
			return err
		}
		return s.writeMutationBuffer(ctx, it, rb, mode, arrowSchema)
	case writeModeReplace:
		// A replace that received no rows has no files and empties the table.
		if updated, err = rb.files.commitReplace(ctx, it.tbl); err != nil {
			return fmt.Errorf("replace: %w", err)
		}
	case writeModeAppend:
		if rb.files == nil {
			return nil
		}
		if done, err := landed(ctx, it.tbl, rb.landing); err != nil || done {
			return err
		}
		if updated, err = rb.files.commitAppend(ctx, it.tbl); err != nil {
			return fmt.Errorf("append: %w", err)
		}
	default:
		return fmt.Errorf("unsupported write mode %q", mode)
	}
	it.tbl = updated
	it.schema = updated.Schema()
	return nil
}

// emptyFirst empties the table of a truncated buffer whose rows still need
// folding by key, in a snapshot of its own. If the rows then fail to land, the
// epoch is read again and truncates again.
func (rb *recordBuf) emptyFirst(ctx context.Context, it *iceTable) error {
	if !rb.truncate {
		return nil
	}
	var none *streamedFiles
	emptied, err := none.commitReplace(ctx, it.tbl)
	if err != nil {
		return fmt.Errorf("truncate: %w", err)
	}
	it.tbl = emptied
	return nil
}

func (s *Sink) writeMutationBuffer(ctx context.Context, it *iceTable, rb *recordBuf, mode writeMode, arrowSchema *arrow.Schema) error {
	var (
		deleteIDs    []int
		deleteSchema *arrow.Schema
	)
	if mergeOnRead(it.tbl, mode, rb.policy.Keys) {
		var err error
		if deleteIDs, deleteSchema, err = equalityDeleteSchema(it, rb.policy.Keys); err != nil {
			return err
		}
	} else if has, err := hasDeleteFiles(ctx, it.tbl); err != nil {
		return fmt.Errorf("%s: read manifests: %w", mode, err)
	} else if has {
		return fmt.Errorf("%s: table has delete files that a copy-on-write rewrite would drop; compact them or set the table back to merge-on-read", mode)
	}
	m, err := foldMutations(it, rb, rb.policy.Keys, deleteSchema != nil)
	if err != nil {
		return err
	}
	if m.touched == 0 {
		return nil
	}
	if len(rb.masks) > 0 {
		defer m.inherited.close()
		if err := m.resolve(ctx, it); err != nil {
			return fmt.Errorf("resolve partial updates: %w", err)
		}
	}
	if deleteSchema != nil {
		return commitRowDelta(ctx, it, m, deleteIDs, deleteSchema, arrowSchema)
	}

	// Overwrite always rewrites files, where Delete follows write.delete.mode and
	// could leave position deletes a later rewrite would drop.
	txn := it.tbl.NewTransaction()
	if err := m.pin(txn); err != nil {
		return err
	}
	rdr := array.ReaderFromIter(arrowSchema, owned(m.live(ctx, arrowSchema)))
	defer rdr.Release()
	if err := txn.Overwrite(ctx, rdr, nil, table.WithOverwriteFilter(m.filter)); err != nil {
		return fmt.Errorf("%s: %w", mode, err)
	}
	updated, err := commitTransaction(ctx, txn)
	if err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	it.tbl = updated
	it.schema = updated.Schema()
	return nil
}

// mergeOnRead reports whether the table asks for merge-on-read: write.merge.mode
// governs upsert and merge, write.delete.mode pure deletes. Iceberg defaults
// both to copy-on-write. Format v1 tables cannot hold delete files, and a
// partitioned delete must land in the partition of the row it shadows, which an
// update may have moved, so both fall back to copy-on-write. Floating-point
// columns cannot be equality-delete keys, so a float key falls back too.
func mergeOnRead(tbl *table.Table, mode writeMode, keys []string) bool {
	key := writeMergeModeKey
	if mode == writeModeDelete {
		key = table.WriteDeleteModeKey
	}
	if tbl.Properties().Get(key, table.WriteModeCopyOnWrite) != table.WriteModeMergeOnRead {
		return false
	}
	if tbl.Metadata().Version() < 2 || !tbl.Spec().IsUnpartitioned() {
		return false
	}
	for _, k := range keys {
		if field, ok := tbl.Schema().FindFieldByName(k); ok {
			switch field.Type.(type) {
			case iceberg.Float32Type, iceberg.Float64Type:
				return false
			}
		}
	}
	return true
}

// hasDeleteFiles reports whether the current snapshot tracks any live delete
// files. iceberg-go's copy-on-write rewrite reads data files without their
// delete files, so rewriting such a table would resurrect deleted rows. The
// manifest list is read because the snapshot summary totals are optional.
func hasDeleteFiles(ctx context.Context, tbl *table.Table) (bool, error) {
	snap := tbl.CurrentSnapshot()
	if snap == nil {
		return false, nil
	}
	fs, err := tbl.FS(ctx)
	if err != nil {
		return false, err
	}
	manifests, err := snap.Manifests(fs)
	if err != nil {
		return false, err
	}
	for _, m := range manifests {
		if m.ManifestContent() == iceberg.ManifestContentDeletes && m.AddedDataFiles()+m.ExistingDataFiles() > 0 {
			return true, nil
		}
	}
	return false, nil
}

// equalityDeleteSchema resolves the key columns to field IDs and the Arrow
// schema the equality-delete writer expects for them.
func equalityDeleteSchema(it *iceTable, keys []string) ([]int, *arrow.Schema, error) {
	ids := make([]int, len(keys))
	for i, key := range keys {
		field, ok := it.schema.FindFieldByName(key)
		if !ok {
			return nil, nil, fmt.Errorf("primary key %q is not in iceberg schema", key)
		}
		ids[i] = field.ID
	}
	keySchema, err := it.schema.Select(true, keys...)
	if err != nil {
		return nil, nil, err
	}
	sc, err := table.SchemaToArrowSchemaWithOptions(keySchema, table.ArrowSchemaOptions{IncludeFieldIDs: true, TableProperties: it.tbl.Properties()})
	if err != nil {
		return nil, nil, err
	}
	return ids, sc, nil
}

// commitRowDelta writes every touched key as an equality delete and the
// surviving rows as data files, committed as one snapshot. The deletes only
// shadow rows from earlier snapshots, so the rows added beside them survive.
// The deletes come from the buffer's in-memory key columns and the rows stream
// from the buffer as the writer consumes them, so memory follows the writers'
// open files rather than the epoch's size.
func commitRowDelta(ctx context.Context, it *iceTable, m *mutation, deleteIDs []int, deleteSchema, arrowSchema *arrow.Schema) error {
	txn := it.tbl.NewTransaction()
	if err := m.pin(txn); err != nil {
		return err
	}
	rd := txn.NewRowDelta(nil)
	// WriteEqualityDeletes retains what it keeps and releases nothing it is
	// handed, so it takes the batches borrowed. Each group of keys is written
	// before the next is read, so the deletes hold one row group's worth.
	err := m.deleteGroups(ctx, deleteSchema, rowGroupBytes, func(keys iter.Seq2[arrow.RecordBatch, error]) error {
		deletes, err := txn.WriteEqualityDeletes(ctx, deleteIDs, keys)
		if err != nil {
			return err
		}
		rd.AddDeletes(deletes...)
		return nil
	})
	if err != nil {
		return fmt.Errorf("write equality deletes: %w", err)
	}
	// WriteRecords releases every batch it is handed, including the one it
	// stops on.
	for df, err := range table.WriteRecords(ctx, it.tbl, arrowSchema, owned(m.live(ctx, arrowSchema)), writeOptions(it.tbl, m.rb.rowBytes, rowGroupBytes)...) {
		if err != nil {
			return fmt.Errorf("write data files: %w", err)
		}
		rd.AddRows(df)
	}
	if err := rd.Commit(ctx); err != nil {
		return fmt.Errorf("row delta: %w", err)
	}
	updated, err := commitTransaction(ctx, txn)
	if err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	it.tbl = updated
	it.schema = updated.Schema()
	return nil
}
