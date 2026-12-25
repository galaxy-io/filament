package arrowbatch

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

type collect struct {
	chunks  []*Batch
	drained []int
	fail    error
}

func (c *collect) Chunk(ch *Batch) error {
	if c.fail != nil {
		return c.fail
	}
	c.chunks = append(c.chunks, ch)
	return nil
}

func (c *collect) Drained(_ rowmodel.Meta, rows int) error {
	c.drained = append(c.drained, rows)
	return nil
}

func testSchema() rowmodel.Schema {
	return rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2, Nullable: true},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ, Nullable: true},
	}}
}

func TestNullBecauseCountsByChunkColumnAndRule(t *testing.T) {
	c := &collect{}
	schema := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2, Nullable: true},
		{Name: "tax", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2, Nullable: true},
	}}
	b := NewBuilder(Schema(schema), nil, Options{MaxRows: 2}, c)
	t.Cleanup(func() {
		_ = b.Close()
		for _, chunk := range c.chunks {
			chunk.Release()
		}
	})
	for _, rule := range []string{"decimal.nan", "decimal.infinity"} {
		b.NullBecause("decimal.nan")
		b.NullBecause(rule)
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	b.Null()
	b.Null()
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(c.chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(c.chunks))
	}
	first, second := c.chunks[0], c.chunks[1]
	want := []Flag{
		{Column: "amount", Rule: "decimal.nan", Values: 2},
		{Column: "tax", Rule: "decimal.nan", Values: 1},
		{Column: "tax", Rule: "decimal.infinity", Values: 1},
	}
	if !slices.Equal(first.Flagged, want) || len(second.Flagged) != 0 {
		t.Fatalf("flags = %+v then %+v", first.Flagged, second.Flagged)
	}
	for _, col := range first.Rows().Columns() {
		if col.NullN() != 2 {
			t.Fatalf("got %d nulls, want 2", col.NullN())
		}
	}
	first.Rows().Retain()
	replaced := first.WithRows(first.Rows())
	defer replaced.Release()
	if !slices.Equal(replaced.Flagged, want) {
		t.Fatalf("WithRows lost flags: %+v", replaced.Flagged)
	}
}

func TestBuilderFlushesOnMaxRows(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), memory.DefaultAllocator, Options{MaxRows: 2}, c)
	for i := range 5 {
		b.Int64(int64(i))
		if i%2 == 0 {
			b.String("n")
		} else {
			b.Null()
		}
		b.Decimal(decimal128.FromI64(int64(i * 100)))
		b.Timestamp(int64(i))
		if err := b.EndRow(rowmodel.Meta{Op: rowmodel.OpInsert}); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(c.chunks))
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(c.chunks) != 3 || c.chunks[2].Rows().NumRows() != 1 {
		t.Fatalf("after flush: %d chunks", len(c.chunks))
	}
	ids := c.chunks[1].Rows().Column(0).(*array.Int64)
	if ids.Value(0) != 2 || ids.Value(1) != 3 {
		t.Fatalf("chunk 1 ids = %v", ids)
	}
	names := c.chunks[1].Rows().Column(1).(*array.String)
	if !names.IsNull(1) || names.Value(0) != "n" {
		t.Fatalf("names = %v", names)
	}
	for _, ch := range c.chunks {
		if ch.Operations().Len() != 0 {
			t.Fatalf("insert-only chunk has ops %v", ch.Operations())
		}
	}
	// Flush with nothing buffered emits nothing.
	if err := b.Flush(); err != nil || len(c.chunks) != 3 {
		t.Fatalf("empty flush: err=%v chunks=%d", err, len(c.chunks))
	}
}

func TestBuilderOpsAndLastMeta(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 10}, c)
	row := func(op rowmodel.Operation, key string) {
		b.Int64(1)
		b.Null()
		b.Null()
		b.Null()
		if err := b.EndRow(rowmodel.Meta{Op: op, Key: []string{key}}); err != nil {
			t.Fatal(err)
		}
	}
	row(rowmodel.OpInsert, "a")
	row(rowmodel.OpUpdate, "b")
	row(rowmodel.OpInsert, "c")
	if err := b.Drain(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if len(c.chunks) != 1 || len(c.drained) != 1 || c.drained[0] != 3 {
		t.Fatalf("chunks=%d drained=%v", len(c.chunks), c.drained)
	}
	ch := c.chunks[0]
	want := []rowmodel.Operation{rowmodel.OpInsert, rowmodel.OpUpdate, rowmodel.OpInsert}
	ops := ch.Operations()
	if ops.Len() != 3 || ops.At(0) != want[0] || ops.At(1) != want[1] || ops.At(2) != want[2] {
		t.Fatalf("ops = %v", ops)
	}
	if len(ch.Last.Key) != 1 || ch.Last.Key[0] != "c" {
		t.Fatalf("last = %+v", ch.Last)
	}
}

func TestBuilderCopiesBorrowedKey(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 2}, c)
	key := make([]string, 1)
	for i := range 4 {
		key[0] = string(rune('a' + i))
		b.Int64(int64(i))
		b.Null()
		b.Null()
		b.Null()
		if err := b.EndRow(rowmodel.Meta{Key: key}); err != nil {
			t.Fatal(err)
		}
	}
	key[0] = "overwritten"
	if len(c.chunks) != 2 || c.chunks[0].Last.Key[0] != "b" || c.chunks[1].Last.Key[0] != "d" {
		t.Fatalf("chunk keys = %v, %v", c.chunks[0].Last.Key, c.chunks[1].Last.Key)
	}
}

func TestBuilderMaxBytes(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 100, MaxBytes: 80}, c)
	for i := range 4 {
		b.Int64(int64(i))
		b.String("0123456789") // 14 bytes counted + 8 for id + 16 and 8 for the nulls = 46/row
		b.Null()
		b.Null()
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	if len(c.chunks) != 2 || c.chunks[0].Rows().NumRows() != 2 {
		t.Fatalf("chunks = %d", len(c.chunks))
	}
}

// wideSchema alternates nullable int64 and string columns.
func wideSchema(cols int) rowmodel.Schema {
	fields := make([]rowmodel.Field, cols)
	for i := range fields {
		fields[i] = rowmodel.Field{Name: "c" + strconv.Itoa(i), Logical: rowmodel.LogicalInt64, Nullable: true}
		if i%2 == 1 {
			fields[i].Logical = rowmodel.LogicalString
		}
	}
	return rowmodel.Schema{Resource: "wide", Fields: fields}
}

// A chunk of a few rows must not hold storage sized for MaxRows, whether it is
// the first chunk or follows a full one.
func TestBuilderSmallChunkHoldsLittleMemory(t *testing.T) {
	const cols = 50
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	c := &collect{}
	b := NewBuilder(Schema(wideSchema(cols)), alloc, Options{MaxRows: 100_000}, c)
	if got := alloc.CurrentAlloc(); got > 2*reserveBytes {
		t.Fatalf("new builder reserved %d bytes, want at most %d", got, 2*reserveBytes)
	}
	write := func(rows int) {
		t.Helper()
		for range rows {
			for i := range cols {
				if i%2 == 1 {
					b.String("x")
				} else {
					b.Int64(1)
				}
			}
			if err := b.EndRow(rowmodel.Meta{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	write(10)
	write(100_000)
	write(10)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	c.chunks[1].Release()
	if got := alloc.CurrentAlloc(); got > 2*reserveBytes {
		t.Fatalf("two 10-row chunks hold %d bytes, want at most %d", got, 2*reserveBytes)
	}
	c.chunks[0].Release()
	c.chunks[2].Release()
	alloc.AssertSize(t, 0)
}

// A stream flushes at every source transaction, and a sink may hold those
// chunks until it commits. They must not each hold a full reservation.
func TestBuilderSmallChunksStaySmall(t *testing.T) {
	const cols, chunks = 16, 1000
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	c := &collect{}
	b := NewBuilder(Schema(wideSchema(cols)), alloc, Options{MaxRows: 100_000}, c)
	for range chunks {
		for i := range cols {
			if i%2 == 1 {
				b.String("x")
				continue
			}
			b.Int64(1)
		}
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
		if err := b.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if got, most := alloc.CurrentAlloc(), 2*reserveBytes+chunks*cols*2048; got > most {
		t.Fatalf("%d one-row chunks hold %d bytes, want at most %d", chunks, got, most)
	}
	for _, ch := range c.chunks {
		ch.Release()
	}
	alloc.AssertSize(t, 0)
}

// Nulls take storage, so a wide and mostly empty row still reaches MaxBytes.
func TestBuilderNullsCountTowardMaxBytes(t *testing.T) {
	const cols = 2000
	c := &collect{}
	b := NewBuilder(Schema(wideSchema(cols)), nil, Options{MaxRows: 100_000, MaxBytes: 1 << 20}, c)
	for range 1000 {
		for range cols {
			b.Null()
		}
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	// Each row counts 12,000 bytes, so a chunk closes every 88 rows.
	if len(c.chunks) != 11 || c.chunks[0].Rows().NumRows() != 88 {
		t.Fatalf("chunks = %d, first has %d rows", len(c.chunks), c.chunks[0].Rows().NumRows())
	}
	for _, ch := range c.chunks {
		ch.Release()
	}
}

func TestBuilderRequestFlush(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 100}, c)
	b.Int64(1)
	b.Null()
	b.Null()
	b.RequestFlush() // lands after this row closes, never inside it
	b.Null()
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if len(c.chunks) != 1 || c.chunks[0].Rows().NumRows() != 1 {
		t.Fatalf("chunks = %d", len(c.chunks))
	}
}

func TestBuilderErrors(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 100}, c)
	b.Int64(1)
	b.Int64(2) // wrong type for "name"
	if err := b.EndRow(rowmodel.Meta{}); err == nil {
		t.Fatal("type mismatch not reported")
	}
	if err := b.Flush(); err == nil {
		t.Fatal("error not sticky")
	}

	b = NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 100}, c)
	b.Int64(1)
	if err := b.EndRow(rowmodel.Meta{}); err == nil {
		t.Fatal("short row not reported")
	}

	b = NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 100}, c)
	b.Int64(1)
	if err := b.Flush(); !errors.Is(err, errMidRow) {
		t.Fatalf("mid-row flush: %v", err)
	}

	c = &collect{fail: errors.New("closed")}
	b = NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 1}, c)
	b.Int64(1)
	b.Null()
	b.Null()
	b.Null()
	if err := b.EndRow(rowmodel.Meta{}); err == nil || err.Error() != "closed" {
		t.Fatalf("receiver error not surfaced: %v", err)
	}
}

type blockedHandoff struct {
	collect
	entered chan struct{}
	release chan struct{}
}

func (r *blockedHandoff) Chunk(batch *Batch) error {
	if len(r.chunks) == 0 {
		close(r.entered)
		<-r.release
	}
	return r.collect.Chunk(batch)
}

func TestFlushRequestDuringBackpressureDoesNotSplitNextBatch(t *testing.T) {
	receiver := &blockedHandoff{entered: make(chan struct{}), release: make(chan struct{})}
	allocator := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer allocator.AssertSize(t, 0)
	builder := NewBuilder(Schema(testSchema()), allocator, Options{MaxRows: 2}, receiver)
	defer func() {
		_ = builder.Close()
		for _, batch := range receiver.chunks {
			batch.Release()
		}
	}()
	appendRow := func(id int64) error {
		builder.Int64(id)
		builder.Null()
		builder.Null()
		builder.Null()
		return builder.EndRow(rowmodel.Meta{})
	}
	done := make(chan error, 1)
	go func() {
		if err := appendRow(1); err != nil {
			done <- err
			return
		}
		done <- appendRow(2)
	}()
	<-receiver.entered
	// The timer ticks while the full writer queue blocks the completed batch.
	builder.RequestFlush()
	close(receiver.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := appendRow(3); err != nil {
		t.Fatal(err)
	}
	if len(receiver.chunks) != 1 {
		t.Fatal("stale timer request flushed the next batch after one row")
	}
	if err := appendRow(4); err != nil {
		t.Fatal(err)
	}
	if len(receiver.chunks) != 2 || receiver.chunks[1].NumRows() != 2 {
		t.Fatal("next batch did not reach its row limit")
	}
	// A new timer request after the handoff must still be honored.
	builder.RequestFlush()
	if err := appendRow(5); err != nil {
		t.Fatal(err)
	}
	if len(receiver.chunks) != 3 || receiver.chunks[2].NumRows() != 1 {
		t.Fatal("new flush request was lost")
	}
}

func TestBuilderRetainsIndependentRowKeysForEachChunk(t *testing.T) {
	c := &collect{}
	schema := Schema(rowmodel.Schema{Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}}})
	b := NewBuilder(schema, memory.DefaultAllocator, Options{MaxRows: 2, RetainRowKeys: true}, c)
	defer b.Close()
	defer func() {
		for _, chunk := range c.chunks {
			chunk.Release()
		}
	}()
	key := []string{""}
	for _, value := range []string{"", "one", "two", "three"} {
		b.Int64(1)
		key[0] = value
		var meta rowmodel.Meta
		if value != "" {
			meta.Key = key
		}
		if err := b.EndRow(meta); err != nil {
			t.Fatal(err)
		}
	}
	key[0] = "reused"
	if got := c.chunks[0].RowKey(0); got != nil {
		t.Fatalf("first row should have no key: %v", got)
	}
	for i, want := range []string{"one", "two", "three"} {
		row := i + 1
		if got := c.chunks[row/2].RowKey(row % 2); len(got) != 1 || got[0] != want {
			t.Fatalf("row %d key = %v, want %q", row, got, want)
		}
	}
}

func TestUpdateFieldMasks(t *testing.T) {
	c := &collect{}
	b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 11}, c)
	defer b.Close()
	for i := range 22 {
		b.Int64(int64(i))
		b.Null()
		b.Null()
		b.Null()
		var indexes []int
		if i == 1 || i == 9 {
			indexes = []int{1, 3}
		}
		if err := b.EndRow(rowmodel.Meta{Op: rowmodel.OpUpdate, Unchanged: indexes}); err != nil {
			t.Fatal(err)
		}
		clear(indexes)
	}
	first, second := c.chunks[0], c.chunks[1]
	defer first.Release()
	defer second.Release()
	if !first.HasPartialUpdates() || second.HasPartialUpdates() {
		t.Fatal("masks leaked across chunks")
	}
	for i := range 11 {
		for j := range 4 {
			if first.IsUnchanged(i, j) != ((i == 1 || i == 9) && (j == 1 || j == 3)) {
				t.Fatalf("unexpected mask at (%d,%d)", i, j)
			}
		}
	}
	if first.IntegrityCRC() == CRC(first.Rows(), first.Operations()) || second.IntegrityCRC() != CRC(second.Rows(), second.Operations()) {
		t.Fatal("incorrect mask integrity")
	}
	first.Rows().Retain()
	copy := first.WithRows(first.Rows())
	defer copy.Release()
	if !copy.IsUnchanged(9, 3) || copy.IntegrityCRC() != first.IntegrityCRC() {
		t.Fatal("WithRows lost masks")
	}
}

func TestRejectInvalidUnchanged(t *testing.T) {
	for _, meta := range []rowmodel.Meta{
		{Op: rowmodel.OpInsert, Unchanged: []int{1}},
		{Op: rowmodel.OpDelete, Unchanged: []int{1}},
		{Op: rowmodel.OpUpdate, Unchanged: []int{0}},
		{Op: rowmodel.OpUpdate, Unchanged: []int{1, 1}},
		{Op: rowmodel.OpUpdate, Unchanged: []int{4}},
	} {
		b := NewBuilder(Schema(testSchema()), nil, Options{MaxRows: 1}, &collect{})
		b.Int64(1)
		b.Null()
		b.Null()
		b.Null()
		if err := b.EndRow(meta); err == nil {
			t.Errorf("accepted %+v", meta)
		}
		b.Close()
	}
}
