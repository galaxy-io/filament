package delta

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/rowmodel"
)

// allTypes has a column of every logical type.
var allTypes = rowmodel.Schema{
	Resource: "orders",
	Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "flag", Logical: rowmodel.LogicalBool, Nullable: true},
		{Name: "small", Logical: rowmodel.LogicalInt16, Nullable: true},
		{Name: "medium", Logical: rowmodel.LogicalInt32, Nullable: true},
		{Name: "real", Logical: rowmodel.LogicalFloat32, Nullable: true},
		{Name: "double", Logical: rowmodel.LogicalFloat64, Nullable: true},
		{Name: "price", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2, Nullable: true},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "rounded", Logical: rowmodel.LogicalDecimal, Precision: 5, Scale: -2, Nullable: true},
		{Name: "huge", Logical: rowmodel.LogicalDecimal, Precision: 50, Scale: 0, Nullable: true},
		{Name: "body", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "doc", Logical: rowmodel.LogicalJSON, Nullable: true},
		{Name: "key", Logical: rowmodel.LogicalUUID, Nullable: true},
		{Name: "tags", Logical: rowmodel.LogicalArray, Nullable: true},
		{Name: "blob", Logical: rowmodel.LogicalBytes, Nullable: true},
		{Name: "day", Logical: rowmodel.LogicalDate, Nullable: true},
		{Name: "clock", Logical: rowmodel.LogicalTime, Nullable: true},
		{Name: "local", Logical: rowmodel.LogicalTimestamp, Nullable: true},
		{Name: "instant", Logical: rowmodel.LogicalTimestampTZ, Nullable: true},
	},
}

func TestEveryTypeRoundTrips(t *testing.T) {
	env := newTestEnv(t)
	at := time.Date(2026, 12, 19, 10, 30, 0, 250_000_000, time.UTC)
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(allTypes))
	defer builder.Release()
	for row := range 2 {
		if row == 1 {
			builder.Field(0).(*array.Int64Builder).Append(2)
			for i := 1; i < len(allTypes.Fields); i++ {
				builder.Field(i).AppendNull()
			}
			continue
		}
		builder.Field(0).(*array.Int64Builder).Append(1)
		builder.Field(1).(*array.BooleanBuilder).Append(true)
		builder.Field(2).(*array.Int16Builder).Append(-7)
		builder.Field(3).(*array.Int32Builder).Append(70_000)
		builder.Field(4).(*array.Float32Builder).Append(1.5)
		builder.Field(5).(*array.Float64Builder).Append(2.25)
		builder.Field(6).(*array.Decimal128Builder).Append(decimal128.FromI64(12345))
		builder.Field(7).(*array.StringBuilder).Append("123.4567")
		builder.Field(8).(*array.Decimal128Builder).Append(decimal128.FromI64(123))
		builder.Field(9).(*array.StringBuilder).Append("123456789012345678901234567890123456789012345")
		builder.Field(10).(*array.StringBuilder).Append("hello")
		builder.Field(11).(*array.StringBuilder).Append(`{"a":1}`)
		builder.Field(12).(*array.StringBuilder).Append("6f1c2d3e-0000-4000-8000-000000000001")
		builder.Field(13).(*array.StringBuilder).Append("{1,2}")
		builder.Field(14).(*array.BinaryBuilder).Append([]byte{0, 1, 2})
		builder.Field(15).(*array.Date32Builder).Append(arrow.Date32FromTime(at))
		builder.Field(16).(*array.Time64Builder).Append(arrow.Time64((10*3600 + 30*60 + 5) * 1_000_000))
		builder.Field(17).(*array.TimestampBuilder).Append(arrow.Timestamp(at.UnixMicro()))
		builder.Field(18).(*array.TimestampBuilder).Append(arrow.Timestamp(at.UnixMicro()))
	}
	batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
	batch.Resource = "orders"
	s := env.open(t, filament.IngestionFullAppend)
	if err := write(t, s, filament.IngestionFullAppend, allTypes, batch); err != nil {
		t.Fatal(err)
	}

	wantTypes := map[string]string{
		"id": "long", "flag": "boolean", "small": "short", "medium": "integer", "real": "float", "double": "double",
		"price": "decimal(10,2)", "amount": "decimal(38,9)", "rounded": "string", "huge": "string",
		"body": "string", "doc": "string", "key": "string", "tags": "string", "blob": "binary",
		"day": "date", "clock": "string", "local": "timestamp", "instant": "timestamp",
	}
	snap := env.snapshot(t)
	for _, f := range snap.Schema.Fields {
		if got, _ := f.Primitive(); got != wantTypes[f.Name] {
			t.Errorf("%s is %s, want %s", f.Name, got, wantTypes[f.Name])
		}
	}

	tables := env.readTable(t)
	if len(tables) != 1 {
		t.Fatalf("%d files", len(tables))
	}
	tbl := tables[0]
	value := func(name string, row int) string {
		idx := tbl.Schema().FieldIndices(name)
		if len(idx) != 1 {
			t.Fatalf("no column %s in %s", name, tbl.Schema())
		}
		col := tbl.Column(idx[0]).Data().Chunk(0)
		if col.IsNull(row) {
			return "null"
		}
		return col.ValueStr(row)
	}
	want := map[string]string{
		"small": "-7", "price": "123.45", "amount": "123.4567", "rounded": "12300",
		"huge": "123456789012345678901234567890123456789012345", "key": "6f1c2d3e-0000-4000-8000-000000000001",
		"clock": "10:30:05", "local": "2026-12-19T10:30:00.25Z", "instant": "2026-12-19T10:30:00.25Z",
	}
	for name, w := range want {
		if got := value(name, 0); got != w {
			t.Errorf("%s = %q, want %q", name, got, w)
		}
		if got := value(name, 1); got != "null" {
			t.Errorf("%s row 2 = %q, want null", name, got)
		}
	}
	for _, name := range []string{"local", "instant"} {
		typ := tbl.Schema().Field(tbl.Schema().FieldIndices(name)[0]).Type.(*arrow.TimestampType)
		if typ.Unit != arrow.Microsecond || typ.TimeZone != "UTC" {
			t.Errorf("%s is stored as %s, want UTC microseconds", name, typ)
		}
	}
}

func TestDecimalTextThatDoesNotFitFails(t *testing.T) {
	env := newTestEnv(t)
	schema := rowmodel.Schema{Resource: "orders", Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true},
	}}
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer builder.Release()
	builder.Field(0).(*array.Int64Builder).Append(1)
	builder.Field(1).(*array.StringBuilder).Append("1e40")
	batch := arrowbatch.NewBatch(builder.NewRecordBatch(), arrowbatch.NewOperations(nil))
	batch.Resource = "orders"
	defer batch.Release()

	ctx := context.Background()
	s := env.open(t, filament.IngestionFullAppend)
	if err := s.EnsureSchema(ctx, "orders", schema); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: policyFor(filament.IngestionFullAppend)})
	if err == nil || !strings.Contains(err.Error(), "decimal(38,9)") {
		t.Fatalf("err = %v", err)
	}
}

func TestCastWidensIntoExistingColumns(t *testing.T) {
	for _, tt := range []struct {
		from, to string
		ok       bool
	}{
		{"short", "integer", true},
		{"short", "long", true},
		{"integer", "long", true},
		{"float", "double", true},
		{"long", "integer", false},
		{"double", "float", false},
		{"string", "long", false},
		{"date", "timestamp", false},
		{"decimal(10,2)", "decimal(12,4)", true},
		{"short", "byte", true},
		{"integer", "byte", true},
		{"long", "byte", true},
		{"byte", "short", false},
	} {
		from, _ := arrowType(tt.from)
		to, _ := arrowType(tt.to)
		if got := canCast(from, to); got != tt.ok {
			t.Errorf("%s to %s = %v", tt.from, tt.to, got)
		}
	}
}

func TestCastIntoByteColumnsChecksTheRange(t *testing.T) {
	b := array.NewInt64Builder(memory.DefaultAllocator)
	defer b.Release()
	b.AppendValues([]int64{-128, 7, 127}, nil)
	b.AppendNull()
	fits := b.NewArray()
	defer fits.Release()
	got, err := cast(fits, arrow.PrimitiveTypes.Int8)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Release()
	if s := got.String(); s != "[-128 7 127 (null)]" {
		t.Fatalf("cast = %s", s)
	}

	b.AppendValues([]int64{128}, nil)
	over := b.NewArray()
	defer over.Release()
	if _, err := cast(over, arrow.PrimitiveTypes.Int8); err == nil || !strings.Contains(err.Error(), "128") {
		t.Fatalf("err = %v, want 128 refused", err)
	}
}

func TestArrowTypeParsesDecimals(t *testing.T) {
	for name, ok := range map[string]bool{
		"decimal(10,2)": true, "decimal(38, 0)": true, "decimal(39,0)": false, "decimal(5,6)": false, "decimal(0,0)": false, "decimal": false, "interval": false, "timestamp_ntz": false,
	} {
		if _, got := arrowType(name); got != ok {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestConformFitsBatchToTable(t *testing.T) {
	table := deltalog.NewSchema(deltalog.Column("ID", "long"), deltalog.Column("note", "string"), deltalog.Column("extra", "string"))
	b := idBatch(t, ordersSchema, 0, 2)
	defer b.Release()
	rows, err := conform(b.Rows(), table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Release()
	if got := rows.Schema().String(); !strings.Contains(got, "ID: type=int64") || strings.Contains(got, "extra") {
		t.Fatalf("schema = %s: want the table's spelling and no column the batch lacks", got)
	}

	narrow := deltalog.NewSchema(deltalog.Column("id", "long"))
	if _, err := conform(b.Rows(), narrow); err == nil || !strings.Contains(err.Error(), "note") {
		t.Fatalf("err = %v, want the column the table lacks named", err)
	}
}
