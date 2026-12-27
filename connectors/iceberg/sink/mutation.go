package iceberg

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/bitutil"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	iceberg "github.com/apache/iceberg-go"
	"github.com/google/uuid"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// mutation is a buffer folded by key: which buffered rows are their key's last
// and, for copy-on-write, the filter over every touched key. It holds no rows.
// The fold and the equality deletes read only the buffer's key columns, from
// its retained batches or its key spill file, and the surviving rows stream
// from the buffer as their writer consumes them, so a spilled buffer stays on
// disk through the commit.
type mutation struct {
	rb        *recordBuf
	inherited inheritedFields
	touched   int
	// last is a bitmap per buffered batch of the rows that are their key's last.
	last   [][]byte
	filter iceberg.BooleanExpression // copy-on-write only
}

// writeChunkBytes caps the batches handed to iceberg-go's writers, which
// queue up to 64 batches ahead of each Parquet file. Wide rows would otherwise
// queue a gigabyte or more behind a slow writer. Append and replace streams
// slice their batches the same way.
var writeChunkBytes int64 = 1 << 20

// foldMutations finds each key's last row in the buffer's key columns. The
// key index lives only for the fold: it is reduced to one bit per row before
// any writer runs. Copy-on-write (forMergeOnRead false) also collects one
// literal tuple per distinct key and builds the filter from them.
func foldMutations(it *iceTable, rb *recordBuf, keys []string, forMergeOnRead bool) (*mutation, error) {
	type rowPos struct{ batch, row int }
	keyIdx := make([]int, len(keys))
	for n := range keyIdx {
		keyIdx[n] = n
	}
	last := map[string]rowPos{}
	var tuples [][]any
	m := &mutation{rb: rb}
	err := rb.streamKeys(func(bi int, rows arrow.RecordBatch) error {
		m.last = append(m.last, make([]byte, bitutil.BytesForBits(rows.NumRows())))
		for i := range int(rows.NumRows()) {
			k := keyOf(rows, keyIdx, i)
			if _, seen := last[k]; !seen && !forMergeOnRead {
				lits := make([]any, len(keys))
				for n := range keys {
					lit, err := keyLiteral(rows.Column(n), i)
					if err != nil {
						return fmt.Errorf("primary key %q: %w", keys[n], err)
					}
					lits[n] = lit
				}
				tuples = append(tuples, lits)
			}
			last[k] = rowPos{bi, i}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.touched = len(last)
	for _, p := range last {
		bitutil.SetBit(m.last[p.batch], p.row)
	}
	if m.touched > 0 && !forMergeOnRead {
		if m.filter, err = keysExpr(it, keys, tuples); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// mask is batch bi's rows to keep: each key's last row, without deletes when
// ops is given.
func (m *mutation) mask(bi, n int, ops []rowmodel.Operation) []bool {
	keep := make([]bool, n)
	for i := range keep {
		keep[i] = bitutil.BitIsSet(m.last[bi], i) && (len(ops) == 0 || ops[i] != rowmodel.OpDelete)
	}
	return keep
}

// chunkRows is the row count of a slice of rec of about writeChunkBytes.
func chunkRows(rec arrow.RecordBatch) int64 {
	n := rec.NumRows()
	if size := arrowbatch.Bytes(rec); size > writeChunkBytes {
		return max(1, n*writeChunkBytes/size)
	}
	return max(1, n)
}

// errStopped ends a buffer stream whose consumer stopped iterating.
var errStopped = errors.New("iceberg sink: consumer stopped")

// deletes yields every touched key once, from its last row, conformed to
// target. Inserts get a delete too, so a replayed epoch replaces its rows
// instead of duplicating them. It reads only the buffer's key columns.
// Batches are borrowed for the duration of the yield.
func (m *mutation) deletes(ctx context.Context, target *arrow.Schema) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		err := m.rb.streamKeys(func(bi int, keys arrow.RecordBatch) error {
			return yieldChunks(ctx, keys, m.mask(bi, int(keys.NumRows()), nil), target, yield)
		})
		if err != nil && !errors.Is(err, errStopped) {
			yield(nil, err)
		}
	}
}

// deleteGroups hands write the touched keys of deletes in groups of about
// groupBytes, one group at a time. iceberg-go holds every key batch of one
// write until it reaches the table's target file size, 512 MiB by default, so
// one write of the whole epoch would hold all of its keys before writing any.
// A group's batches stay valid until write returns. The groups carry no
// errors: iceberg-go v0.7.0 panics on an input error in a goroutine nothing
// recovers, so a read error ends the groups here and is returned instead.
func (m *mutation) deleteGroups(ctx context.Context, target *arrow.Schema, groupBytes int64, write func(iter.Seq2[arrow.RecordBatch, error]) error) error {
	var (
		group []arrow.RecordBatch
		size  int64
	)
	release := func() {
		for _, b := range group {
			b.Release()
		}
		group, size = group[:0], 0
	}
	defer release()
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		err := write(func(yield func(arrow.RecordBatch, error) bool) {
			for _, b := range group {
				if !yield(b, nil) {
					return
				}
			}
		})
		release()
		return err
	}
	for keys, err := range m.deletes(ctx, target) {
		if err != nil {
			return err
		}
		keys.Retain()
		group = append(group, keys)
		if size += arrowbatch.Bytes(keys); size >= groupBytes {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

// live streams each key's last row unless it is a delete, conformed to
// target, reading the buffer back as the writer consumes it. Batches are
// borrowed for the duration of the yield. Both sequences can be ranged again,
// as a retried commit does.
func (m *mutation) live(ctx context.Context, target *arrow.Schema) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		bi := 0
		err := m.rb.stream(func(rows arrow.RecordBatch, ops []rowmodel.Operation) error {
			keep := m.mask(bi, int(rows.NumRows()), ops)
			resolved := m.inherited.batches[bi]
			bi++
			if resolved != nil {
				return m.inherited.live(ctx, rows, keep, resolved, target, yield)
			}
			return yieldChunks(ctx, rows, keep, target, yield)
		})
		if err != nil && !errors.Is(err, errStopped) {
			yield(nil, err)
		}
	}
}

// yieldChunks selects the masked rows, conforms them to target, and yields
// them in slices of about writeChunkBytes. It returns errStopped when the
// consumer stops.
func yieldChunks(ctx context.Context, rows arrow.RecordBatch, mask []bool, target *arrow.Schema, yield func(arrow.RecordBatch, error) bool) error {
	out, err := selectRows(ctx, rows, mask, target)
	if err != nil || out == nil {
		return err
	}
	defer out.Release()
	n := out.NumRows()
	step := chunkRows(out)
	for lo := int64(0); lo < n; lo += step {
		chunk := out.NewSlice(lo, min(lo+step, n))
		ok := yield(chunk, nil)
		chunk.Release()
		if !ok {
			return errStopped
		}
	}
	return nil
}

// owned hands each borrowed batch to a consumer that releases what it is
// given, such as WriteRecords or a RecordReader.
func owned(batches iter.Seq2[arrow.RecordBatch, error]) iter.Seq2[arrow.RecordBatch, error] {
	return func(yield func(arrow.RecordBatch, error) bool) {
		for b, err := range batches {
			if b != nil {
				b.Retain()
			}
			if !yield(b, err) {
				return
			}
		}
	}
}

// selectRows returns the masked rows conformed to target, or nil when the mask
// selects none.
func selectRows(ctx context.Context, rows arrow.RecordBatch, mask []bool, target *arrow.Schema) (arrow.RecordBatch, error) {
	b := array.NewBooleanBuilder(memory.DefaultAllocator)
	defer b.Release()
	kept := 0
	for _, keep := range mask {
		b.Append(keep)
		if keep {
			kept++
		}
	}
	if kept == 0 {
		return nil, nil
	}
	filter := b.NewArray()
	defer filter.Release()
	selected, err := compute.FilterRecordBatch(ctx, rows, filter, compute.DefaultFilterOptions())
	if err != nil {
		return nil, err
	}
	defer selected.Release()
	return conform(selected, target)
}

// keyOf renders row i's primary key as one string, for last-write-wins folding.
// Each column's text is length-prefixed, so the rendering stays unambiguous
// whatever bytes a key value contains: a string key can hold any byte,
// including a would-be separator.
func keyOf(rows arrow.RecordBatch, keyIdx []int, i int) string {
	var b strings.Builder
	for _, k := range keyIdx {
		s := rows.Column(k).ValueStr(i)
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
	}
	return b.String()
}

// keysExpr builds the filter selecting exactly the given distinct key tuples.
// A single-column key is one set predicate. A composite key picks the column
// with the most distinct values as the set column and groups the tuples by
// their other columns, giving one term per group:
//
//	other = values AND set_column IN (...)
//
// Each term matches exactly its group's tuples, so the OR of terms matches the
// changed keys and nothing else. Keys such as (tenant_id, id) or
// (order_id, line_number) collapse to a few terms; only keys whose every column
// is high-cardinality approach one term per tuple. Terms are joined in a
// balanced tree so nesting depth stays logarithmic.
func keysExpr(it *iceTable, keys []string, tuples [][]any) (iceberg.BooleanExpression, error) {
	if len(keys) == 1 {
		values := make([]any, len(tuples))
		for i, tuple := range tuples {
			values[i] = tuple[0]
		}
		return keyInExpr(it, keys[0], values)
	}

	setCol, most := 0, -1
	for c := range keys {
		distinct := make(map[string]struct{}, len(tuples))
		for _, tuple := range tuples {
			distinct[literalKey(tuple[c])] = struct{}{}
		}
		if len(distinct) > most {
			setCol, most = c, len(distinct)
		}
	}
	otherKeys := make([]string, 0, len(keys)-1)
	for c, key := range keys {
		if c != setCol {
			otherKeys = append(otherKeys, key)
		}
	}

	type group struct {
		others []any
		values []any
	}
	var groups []*group
	byOthers := map[string]*group{}
	for _, tuple := range tuples {
		others := make([]any, 0, len(keys)-1)
		var id strings.Builder
		for c, value := range tuple {
			if c == setCol {
				continue
			}
			others = append(others, value)
			// Length-prefixed, so one value cannot run into the next.
			part := literalKey(value)
			fmt.Fprintf(&id, "%d:%s", len(part), part)
		}
		g := byOthers[id.String()]
		if g == nil {
			g = &group{others: others}
			byOthers[id.String()] = g
			groups = append(groups, g)
		}
		g.values = append(g.values, tuple[setCol])
	}

	terms := make([]iceberg.BooleanExpression, len(groups))
	for i, g := range groups {
		equal, err := keyExpr(it, otherKeys, g.others)
		if err != nil {
			return nil, err
		}
		in, err := keyInExpr(it, keys[setCol], g.values)
		if err != nil {
			return nil, err
		}
		terms[i] = iceberg.NewAnd(equal, in)
	}
	return balancedOr(terms), nil
}

// balancedOr joins terms in a balanced tree rather than a left-deep chain.
func balancedOr(terms []iceberg.BooleanExpression) iceberg.BooleanExpression {
	if len(terms) == 1 {
		return terms[0]
	}
	mid := len(terms) / 2
	return iceberg.NewOr(balancedOr(terms[:mid]), balancedOr(terms[mid:]))
}

// literalKey renders a key literal for grouping. Values come from keyLiteral,
// so the type prefix keeps 1 and "1" apart and []byte compares by content.
func literalKey(value any) string {
	if raw, ok := value.([]byte); ok {
		return "[]byte:" + string(raw)
	}
	return fmt.Sprintf("%T:%v", value, value)
}

// keyInExpr builds one set-membership predicate over a single key column's
// distinct values. Engines test it with a hash lookup per row, where an OR of
// equalities costs one comparison per key per row.
func keyInExpr(it *iceTable, key string, values []any) (iceberg.BooleanExpression, error) {
	field, ok := it.schema.FindFieldByName(key)
	if !ok {
		return nil, fmt.Errorf("primary key %q is not in iceberg schema", key)
	}
	// arrow-go's is_in misreads bit-packed Boolean arrays, so a Boolean column
	// takes equalities.
	if field.Type.Equals(iceberg.PrimitiveTypes.Bool) {
		terms := make([]iceberg.BooleanExpression, len(values))
		for i, value := range values {
			term, err := equalExpr(key, value)
			if err != nil {
				return nil, err
			}
			terms[i] = term
		}
		return balancedOr(terms), nil
	}
	isUUID := field.Type.Equals(iceberg.PrimitiveTypes.UUID)
	lits := make([]iceberg.Literal, len(values))
	for i, value := range values {
		if isUUID {
			text, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("primary key %q: expected uuid text, got %T", key, value)
			}
			u, err := uuid.Parse(text)
			if err != nil {
				return nil, fmt.Errorf("primary key %q: %w", key, err)
			}
			value = u
		}
		lit, err := newKeyLiteral(key, value)
		if err != nil {
			return nil, err
		}
		lits[i] = lit
	}
	return iceberg.SetPredicate(iceberg.OpIn, iceberg.Reference(key), lits), nil
}

// keyExpr builds the equality over one row's key columns; a uuid key column in
// the table binds its literal as a uuid.
func keyExpr(it *iceTable, keys []string, lits []any) (iceberg.BooleanExpression, error) {
	var expr iceberg.BooleanExpression
	for n, key := range keys {
		field, ok := it.schema.FindFieldByName(key)
		if !ok {
			return nil, fmt.Errorf("primary key %q is not in iceberg schema", key)
		}
		lit := lits[n]
		if field.Type.Equals(iceberg.PrimitiveTypes.UUID) {
			s, ok := lit.(string)
			if !ok {
				return nil, fmt.Errorf("primary key %q: expected uuid text, got %T", key, lit)
			}
			u, err := uuid.Parse(s)
			if err != nil {
				return nil, fmt.Errorf("primary key %q: %w", key, err)
			}
			lit = u
		}
		term, err := equalExpr(key, lit)
		if err != nil {
			return nil, err
		}
		if expr == nil {
			expr = term
		} else {
			expr = iceberg.NewAnd(expr, term)
		}
	}
	if expr == nil {
		return nil, fmt.Errorf("empty primary key for iceberg table")
	}
	return expr, nil
}
