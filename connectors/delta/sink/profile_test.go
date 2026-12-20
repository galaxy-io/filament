package delta

import (
	"context"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	conformance "github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
	"github.com/galaxy-io/filament/rowmodel"
)

// Fitting a schema to the profile keeps the Delta type every column gets.
func TestTypeProfileKeepsEveryDeltaType(t *testing.T) {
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
		if got, want := deltaType(landed), deltaType(fields[i]); got != want {
			t.Errorf("%s: lands as %s, was %s", fields[i].Name, got, want)
		}
	}
}

// A decimal wider than Delta's 38 digits lands as a 38-digit decimal instead
// of text.
func TestWideDecimalLandsAsDeltaDecimal(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "wide", Logical: rowmodel.LogicalDecimal, Precision: 50, Scale: 10, Nullable: true},
	}}
	plan, err := conformance.Compile(schema, conformance.Profile{}, typeProfile)
	if err != nil {
		t.Fatal(err)
	}
	if got := deltaType(plan.Schema().Fields[0]); !strings.HasPrefix(got, "decimal(38,") {
		t.Errorf("decimal(50,10) lands as %s", got)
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
	for i, f := range plan.Schema().Fields {
		want, ok := arrowType(deltaType(f))
		if !ok {
			t.Fatalf("%s: no Arrow type for %s", f.Name, deltaType(f))
		}
		col := fitted.Column(i)
		if !arrow.TypeEqual(col.DataType(), want) {
			t.Fatalf("%s is %s, want %s", f.Name, col.DataType(), want)
		}
		out, err := cast(col, want)
		if err != nil {
			t.Fatal(err)
		}
		if out != col {
			t.Errorf("%s was converted again by the sink", f.Name)
		}
		out.Release()
	}
}

// NaN and the infinities of an unbounded numeric (which travels as text) have
// no Delta decimal, so they land as null and are counted, instead of failing
// the write.
func TestDecimalSpecialValuesLandAsNull(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true},
	}}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer b.Release()
	b.Field(0).(*array.StringBuilder).AppendValues([]string{"1.25", "NaN", "Infinity"}, nil)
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
	col := fitted.Column(0)
	if col.IsNull(0) || !col.IsNull(1) || !col.IsNull(2) {
		t.Errorf("nulls = %v %v %v, want false true true", col.IsNull(0), col.IsNull(1), col.IsNull(2))
	}
	if len(altered) == 0 {
		t.Error("the special values were not counted")
	}
}

// A time lands as its text. 24:00, the end of the day Postgres allows, keeps
// its text instead of wrapping to midnight, and a time outside the day lands
// as null and is counted.
func TestTimeOfDayKeepsTheEndOfTheDay(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "at", Logical: rowmodel.LogicalTime, Nullable: true},
	}}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer b.Release()
	const hour = 3600 * 1_000_000
	b.Field(0).(*array.Time64Builder).AppendValues([]arrow.Time64{
		0, 13*hour + 45*60*1_000_000 + 500_000, 24 * hour, 25 * hour,
	}, nil)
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
	if len(altered) != 1 || altered[0].Rule != conformance.RuleTimeRange {
		t.Errorf("altered = %+v, want one time.range count", altered)
	}
	out, err := cast(fitted.Column(0), arrow.BinaryTypes.String)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	text := out.(*array.String)
	for i, want := range []string{"00:00:00", "13:45:00.5", "24:00:00"} {
		if got := text.Value(i); got != want {
			t.Errorf("row %d = %q, want %q", i, got, want)
		}
	}
	if !text.IsNull(3) {
		t.Errorf("25:00 = %q, want null", text.Value(3))
	}
}

// An existing table reports its columns in the terms the pipeline fits to.
func TestDestinationColumnsReadsTheTable(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	s := env.open(t, filament.IngestionFullAppend)

	missing, err := s.DestinationColumns(ctx, "orders")
	if err != nil {
		t.Fatal(err)
	}
	if len(missing.Fields) != 0 || missing.Resource != "orders" {
		t.Fatalf("a missing table reported %+v", missing)
	}

	id := deltalog.Column("id", "long")
	id.Nullable = false
	fields := []deltalog.SchemaField{
		id,
		deltalog.Column("tiny", "byte"),
		deltalog.Column("real", "float"),
		deltalog.Column("price", "decimal(10,2)"),
		deltalog.Column("at", "timestamp"),
		{Name: "tags", Type: []byte(`{"type":"array","elementType":"string","containsNull":true}`), Nullable: true},
	}
	protocol := deltalog.NewProtocol()
	if err := deltalog.NewTable(env.localStore(t), "lake/orders").Commit(ctx, 0, []deltalog.Action{
		{CommitInfo: &deltalog.CommitInfo{Operation: "CREATE TABLE", TxnID: "other"}},
		{Protocol: &protocol},
		{MetaData: &deltalog.Metadata{ID: "x", Format: deltalog.Format{Provider: "parquet"}, SchemaString: deltalog.NewSchema(fields...).String(), PartitionColumns: []string{}}},
	}); err != nil {
		t.Fatal(err)
	}

	d, err := s.DestinationColumns(ctx, "orders")
	if err != nil {
		t.Fatal(err)
	}
	if !d.FoldNames || len(d.Fields) != len(fields) {
		t.Fatalf("got %+v", d)
	}
	byName := map[string]rowmodel.Field{}
	for _, f := range d.Fields {
		byName[f.Name] = f
	}
	if f := byName["id"]; f.Logical != rowmodel.LogicalInt64 || f.Nullable {
		t.Errorf("id = %+v, want a NOT NULL int64", f)
	}
	if f := byName["real"]; f.Logical != rowmodel.LogicalFloat32 {
		t.Errorf("Delta float = %+v, want float32", f)
	}
	if f := byName["price"]; f.Logical != rowmodel.LogicalDecimal || f.Precision != 10 || f.Scale != 2 {
		t.Errorf("price = %+v, want decimal(10,2)", f)
	}
	if !hasKind(d.Extra["tiny"], conformance.IntegerRange{}.Kind()) {
		t.Errorf("byte column has no integer range: %+v", d.Extra["tiny"])
	}
	if !hasKind(d.Extra["tags"], conformance.Unsupported{}.Kind()) {
		t.Errorf("array column is not marked unsupported: %+v", d.Extra["tags"])
	}
}

func hasKind(cs []conformance.Constraint, kind conformance.Kind) bool {
	for _, c := range cs {
		if c.Kind() == kind {
			return true
		}
	}
	return false
}
