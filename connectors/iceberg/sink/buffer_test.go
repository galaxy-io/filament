package iceberg

import (
	"context"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestRecordBufOwnsInMemoryBatchUntilClose(t *testing.T) {
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	b := testBatch(t, alloc)
	rb := newRecordBuf(newStageBudget(1 << 20))
	keyed(t, rb)

	if err := rb.append(b, arrowbatch.Bytes(b.Rows())); err != nil {
		t.Fatal(err)
	}
	b.Release() // release the pipeline's reference; recordBuf still owns one

	if err := rb.stream(func(rows arrow.RecordBatch, ops []rowmodel.Operation) error {
		if rows.NumRows() != 1 || len(ops) != 1 || ops[0] != rowmodel.OpUpdate {
			t.Fatalf("streamed rows=%d ops=%v", rows.NumRows(), ops)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rb.close(context.Background())
	if b.NumRows() != 0 {
		t.Fatal("buffer close did not release its batch reference")
	}
	alloc.AssertSize(t, 0)
}

func TestRecordBufSpillDoesNotDependOnBatchLifetime(t *testing.T) {
	alloc := memory.NewCheckedAllocator(memory.DefaultAllocator)
	b := testBatch(t, alloc)
	rb := newRecordBuf(newStageBudget(0)) // any non-empty batch spills immediately
	keyed(t, rb)

	if err := rb.append(b, arrowbatch.Bytes(b.Rows())); err != nil {
		t.Fatal(err)
	}
	b.Release()
	if b.NumRows() != 0 {
		t.Fatal("spilled buffer unexpectedly retained the source batch")
	}

	if err := rb.stream(func(rows arrow.RecordBatch, ops []rowmodel.Operation) error {
		if rows.NumRows() != 1 || len(ops) != 1 || ops[0] != rowmodel.OpUpdate {
			t.Fatalf("streamed rows=%d ops=%v", rows.NumRows(), ops)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	rb.close(context.Background())
	alloc.AssertSize(t, 0)
}

// TestStageBudgetIsSharedAcrossBuffers stages two tables under one budget
// that fits a single batch. The second table's batch does not fit beside the
// first, so that buffer spills while the first stays in memory, and closing a
// buffer returns its share.
func TestStageBudgetIsSharedAcrossBuffers(t *testing.T) {
	ctx := context.Background()
	first := testBatch(t, memory.DefaultAllocator)
	defer first.Release()
	size := arrowbatch.Bytes(first.Rows())
	budget := newStageBudget(size)
	a, b := newRecordBuf(budget), newRecordBuf(budget)
	keyed(t, a)
	keyed(t, b)
	if err := a.append(first, size); err != nil {
		t.Fatal(err)
	}
	second := testBatch(t, memory.DefaultAllocator)
	defer second.Release()
	if err := b.append(second, size); err != nil {
		t.Fatal(err)
	}
	if a.file != nil || len(a.mem) != 1 {
		t.Fatalf("first buffer: spilled %v, %d batches in memory", a.file != nil, len(a.mem))
	}
	if b.file == nil || len(b.mem) != 0 {
		t.Fatalf("second buffer: spilled %v, %d batches in memory", b.file != nil, len(b.mem))
	}
	if err := a.close(ctx); err != nil {
		t.Fatal(err)
	}
	if budget.used != 0 {
		t.Fatalf("budget holds %d bytes after the in-memory buffer closed", budget.used)
	}
	if err := b.close(ctx); err != nil {
		t.Fatal(err)
	}
}

// keyed binds rb to a policy keyed on id, as a mutation buffer is before its
// first append.
func keyed(t *testing.T, rb *recordBuf) {
	t.Helper()
	if err := rb.setPolicy(filament.WritePolicy{Keys: []string{"id"}}); err != nil {
		t.Fatal(err)
	}
}

func testBatch(t *testing.T, alloc memory.Allocator) *arrowbatch.Batch {
	t.Helper()
	builder := array.NewInt64Builder(alloc)
	builder.Append(42)
	values := builder.NewArray()
	builder.Release()

	schema := arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil)
	record := array.NewRecordBatch(schema, []arrow.Array{values}, 1)
	values.Release()
	return arrowbatch.NewBatch(record, arrowbatch.NewOperations([]rowmodel.Operation{rowmodel.OpUpdate}))
}
