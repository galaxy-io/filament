package testutil

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// BuildBatch builds an owned batch for resource in schema's Arrow layout from
// row values. A nil value is null. Values take the builder's Go type: bool,
// int16/int32/int64, float32/float64, decimal128.Num, string, []byte, and
// int32 days, int64 micros of day or int64 epoch micros for date, time and
// timestamp columns. ops may be nil for all inserts.
func BuildBatch(resource string, schema rowmodel.Schema, rows [][]any, ops []rowmodel.Operation) *arrowbatch.Batch {
	as := arrowbatch.Schema(schema)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, as)
	defer rb.Release()
	width := as.NumFields()
	for _, row := range rows {
		if len(row) != width {
			panic(fmt.Sprintf("row has %d values, schema has %d", len(row), width))
		}
		for i, v := range row {
			appendValue(rb.Field(i), v)
		}
	}
	if ops == nil {
		ops = make([]rowmodel.Operation, len(rows))
	}
	b := arrowbatch.NewBatch(rb.NewRecordBatch(), arrowbatch.NewOperations(ops))
	b.Resource = resource
	return b
}

func appendValue(fb array.Builder, v any) {
	if v == nil {
		fb.AppendNull()
		return
	}
	switch b := fb.(type) {
	case *array.BooleanBuilder:
		b.Append(v.(bool))
	case *array.Int16Builder:
		b.Append(v.(int16))
	case *array.Int32Builder:
		b.Append(v.(int32))
	case *array.Int64Builder:
		b.Append(v.(int64))
	case *array.Float32Builder:
		b.Append(v.(float32))
	case *array.Float64Builder:
		b.Append(v.(float64))
	case *array.Decimal128Builder:
		b.Append(v.(decimal128.Num))
	case *array.StringBuilder:
		b.Append(v.(string))
	case *array.BinaryBuilder:
		b.Append(v.([]byte))
	case *array.Date32Builder:
		b.Append(arrow.Date32(v.(int32)))
	case *array.Time64Builder:
		b.Append(arrow.Time64(v.(int64)))
	case *array.TimestampBuilder:
		b.Append(arrow.Timestamp(v.(int64)))
	default:
		panic(fmt.Sprintf("unsupported builder %T", fb))
	}
}
