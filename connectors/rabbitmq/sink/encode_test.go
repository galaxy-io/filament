package sink

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

func TestSequenceColumnTreatsAllNullAsUnset(t *testing.T) {
	rec := sequenceRecord(t, func(b *array.Int64Builder) {
		b.AppendNull()
		b.AppendNull()
	})
	ids, err := sequenceColumn(rec)
	if err != nil || ids != nil {
		t.Fatalf("all-null sequence: ids=%v err=%v", ids, err)
	}
}

func TestSequenceColumnRejectsMixedNull(t *testing.T) {
	rec := sequenceRecord(t, func(b *array.Int64Builder) {
		b.AppendNull()
		b.Append(1)
	})
	if _, err := sequenceColumn(rec); err == nil {
		t.Fatal("mixed null sequence accepted")
	}
}

func TestSequenceColumnReturnsValues(t *testing.T) {
	rec := sequenceRecord(t, func(b *array.Int64Builder) {
		b.Append(1)
		b.Append(2)
	})
	ids, err := sequenceColumn(rec)
	if err != nil || len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("sequence values: ids=%v err=%v", ids, err)
	}
}

func sequenceRecord(t *testing.T, fill func(*array.Int64Builder)) arrow.RecordBatch {
	t.Helper()
	schema := arrow.NewSchema([]arrow.Field{{
		Name: rowmodel.AuditSequenceField, Type: arrow.PrimitiveTypes.Int64, Nullable: true,
	}}, nil)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	t.Cleanup(rb.Release)
	fill(rb.Field(0).(*array.Int64Builder))
	rec := rb.NewRecordBatch()
	t.Cleanup(rec.Release)
	return rec
}
