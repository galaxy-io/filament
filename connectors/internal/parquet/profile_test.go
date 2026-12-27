package parquet

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/connectors/internal/encoder"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestDecimalScaleNormalization(t *testing.T) {
	for _, tc := range []struct {
		scale, precision, landed int
		value                    int64
	}{{-2, 6, 0, 123400}, {6, 6, 6, 1234}, {2, 4, 2, 1234}} {
		model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "n", Logical: rowmodel.LogicalDecimal, Precision: 4, Scale: tc.scale}}}
		schema := arrowbatch.Schema(model)
		if tc.scale != tc.landed || tc.precision != 4 {
			if _, err := NewEncoder(schema, encoder.CompressionSnappy); err == nil {
				t.Fatal("accepted invalid decimal")
			}
		}
		plan, err := conform.Compile(model, conform.Profile{}, TypeProfile(), conform.WithMode(conform.Enforce))
		if err != nil {
			t.Fatal(err)
		}
		b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
		defer b.Release()
		b.Field(0).(*array.Decimal128Builder).Append(decimal128.FromI64(1234))
		raw := b.NewRecordBatch()
		defer raw.Release()
		out, changes, err := plan.Apply(nil, raw)
		if err != nil {
			t.Fatal(err)
		}
		defer out.Release()
		f := plan.Schema().Fields[0]
		if len(changes) != 0 || f.Precision != tc.precision || f.Scale != tc.landed || out.Column(0).(*array.Decimal128).Value(0) != decimal128.FromI64(tc.value) {
			t.Fatalf("%v %v %v", f, out, changes)
		}
		enc, err := NewEncoder(out.Schema(), encoder.CompressionSnappy)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := enc.EncodeBatch(nil, out); err != nil {
			t.Fatal(err)
		}
		if _, _, err := enc.Finalize(nil); err != nil {
			t.Fatal(err)
		}
	}
}

// Ordinary Parquet shapes require no rewrite.
func TestTypeProfileAltersNothing(t *testing.T) {
	profile := TypeProfile()
	conformtest.Declares(t, profile)
	plan, err := conform.Compile(rowmodel.Schema{Resource: "t", Fields: conformtest.Fields()}, conform.Profile{}, profile)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Errorf("the plan rewrites a batch: lands as %+v", plan.Schema().Fields)
	}
}
