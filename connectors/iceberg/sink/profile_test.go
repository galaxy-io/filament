package iceberg

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	conformance "github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// The profile describes Iceberg's bounds to the pipeline. It must not move
// any column the sink already materializes, or existing tables would drift.
func TestTypeProfileKeepsEveryIcebergType(t *testing.T) {
	fields := []rowmodel.Field{
		{Name: "unbounded", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "money", Logical: rowmodel.LogicalDecimal, Precision: 18, Scale: 4, Nullable: true},
		{Name: "widest", Logical: rowmodel.LogicalDecimal, Precision: 38, Scale: 10, Nullable: true},
	}
	for _, logical := range rowmodel.LogicalTypes {
		if logical != rowmodel.LogicalDecimal {
			fields = append(fields, rowmodel.Field{Name: string(logical), Logical: logical, Nullable: true})
		}
	}
	schema := rowmodel.Schema{Resource: "t", Fields: fields}
	plan, err := conformance.Compile(schema, conformance.Profile{}, typeProfile)
	if err != nil {
		t.Fatal(err)
	}
	for i, landed := range plan.Schema().Fields {
		if got, want := logicalToIceType(landed), logicalToIceType(fields[i]); !got.Equals(want) {
			t.Errorf("%s: lands as %s, was %s", fields[i].Name, got, want)
		}
	}
}

// A batch fitted by the pipeline already has the storage the table wants, so
// the sink's own cast shares its columns instead of converting them.
func TestFittedBatchNeedsNoCast(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "qty", Logical: rowmodel.LogicalInt16, Nullable: true},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true},
	}}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer b.Release()
	b.Field(0).(*array.Int16Builder).Append(7)
	b.Field(1).(*array.StringBuilder).Append("12.5")
	rec := b.NewRecordBatch()
	defer rec.Release()

	plan, err := conformance.Compile(schema, conformance.Profile{}, typeProfile)
	if err != nil {
		t.Fatal(err)
	}
	fitted, altered, err := plan.Apply(memory.DefaultAllocator, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer fitted.Release()
	if len(altered) != 0 {
		t.Errorf("values that fit were counted as altered: %+v", altered)
	}
	want := []arrow.DataType{arrow.PrimitiveTypes.Int32, &arrow.Decimal128Type{Precision: defaultDecimalPrec, Scale: defaultDecimalScale}}
	for i, typ := range want {
		col := fitted.Column(i)
		if !arrow.TypeEqual(col.DataType(), typ) {
			t.Fatalf("column %d is %s, want %s", i, col.DataType(), typ)
		}
		out, err := cast(col, typ)
		if err != nil {
			t.Fatal(err)
		}
		if out != col {
			t.Errorf("column %d was converted again by the sink", i)
		}
		out.Release()
	}
}
