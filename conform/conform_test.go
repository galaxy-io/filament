package conform_test

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

// column is one test column: its field and its values, nil meaning null.
type column struct {
	field  rowmodel.Field
	values []any
}

// checked returns an allocator that fails the test if anything built from it
// is still held once the test's own cleanups have run.
func checked(t *testing.T) *memory.CheckedAllocator {
	t.Helper()
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	t.Cleanup(func() { mem.AssertSize(t, 0) })
	return mem
}

func profile(t rowmodel.LogicalType, c ...conform.Constraint) conform.Profile {
	return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{t: c}}
}

// record builds a batch in the Arrow storage the engine uses for the fields.
func record(t *testing.T, mem memory.Allocator, cols ...column) (rowmodel.Schema, arrow.RecordBatch) {
	t.Helper()
	schema := rowmodel.Schema{Resource: "orders"}
	for _, c := range cols {
		schema.Fields = append(schema.Fields, c.field)
	}
	b := array.NewRecordBuilder(mem, arrowbatch.Schema(schema))
	defer b.Release()
	for i, c := range cols {
		for _, v := range c.values {
			appendValue(t, b.Field(i), v)
		}
	}
	rec := b.NewRecordBatch()
	t.Cleanup(rec.Release)
	return schema, rec
}

func appendValue(t *testing.T, b array.Builder, v any) {
	t.Helper()
	if v == nil {
		b.AppendNull()
		return
	}
	switch b := b.(type) {
	case *array.Int64Builder:
		b.Append(v.(int64))
	case *array.Int16Builder:
		b.Append(v.(int16))
	case *array.Float32Builder:
		b.Append(v.(float32))
	case *array.Float64Builder:
		b.Append(v.(float64))
	case *array.StringBuilder:
		b.Append(v.(string))
	case *array.Date32Builder:
		b.Append(arrow.Date32FromTime(v.(time.Time)))
	case *array.TimestampBuilder:
		b.Append(arrow.Timestamp(v.(time.Time).UnixMicro()))
	case *array.Time64Builder:
		b.Append(arrow.Time64(v.(time.Duration) / time.Microsecond))
	case *array.BinaryBuilder:
		b.Append(v.([]byte))
	case *array.Decimal128Builder:
		if n, ok := v.(decimal128.Num); ok {
			b.Append(n)
			return
		}
		dt := b.Type().(*arrow.Decimal128Type)
		n, err := decimal128.FromString(v.(string), dt.Precision, dt.Scale)
		if err != nil {
			t.Fatalf("decimal %q: %v", v, err)
		}
		b.Append(n)
	default:
		t.Fatalf("no test builder for %T", b)
	}
}

// text renders a column's values, "" standing for null.
func text(col arrow.Array) []string {
	out := make([]string, col.Len())
	for i := range out {
		if !col.IsValid(i) {
			continue
		}
		// ValueStr drops a decimal's trailing zeros, which the scale tests need.
		if dec, ok := col.(*array.Decimal128); ok {
			out[i] = dec.Value(i).ToString(dec.DataType().(*arrow.Decimal128Type).Scale)
			continue
		}
		out[i] = col.ValueStr(i)
	}
	return out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d values %q, want %d %q", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("value %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

func counts(altered []conform.ColumnAlteration) map[string]int64 {
	out := map[string]int64{}
	for _, a := range altered {
		out[a.Column+"/"+a.Rule] += a.Values
	}
	return out
}

func apply(t *testing.T, mem memory.Allocator, plan *conform.Plan, rec arrow.RecordBatch) (arrow.RecordBatch, map[string]int64) {
	t.Helper()
	out, altered, err := plan.Apply(mem, rec)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	t.Cleanup(out.Release)
	return out, counts(altered)
}

func TestCompatiblePairPlansNothing(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2, Nullable: true}, []any{"1.25"}},
		column{rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true}, []any{math.NaN()}},
	)
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDecimal: {conform.Decimal{MaxPrecision: 38, MaxScale: 38}},
		rowmodel.LogicalFloat64: {conform.Float{NaN: true, Infinity: true}},
	}}
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Fatal("a schema inside the destination's bounds must plan no step")
	}
	out, altered, err := plan.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if out != rec || len(altered) != 0 {
		t.Fatal("an identity plan must return the record it was given")
	}
}

func TestFloatSpecialsLandAsNull(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true}, []any{1.5, math.NaN(), nil, math.Inf(1), math.Inf(-1)}},
		column{rowmodel.Field{Name: "small", Logical: rowmodel.LogicalFloat32, Nullable: true}, []any{float32(math.NaN()), float32(2), nil, nil, nil}},
	)
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalFloat64: {conform.Float{}},
		rowmodel.LogicalFloat32: {conform.Float{Infinity: true}},
	}}
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"1.5", "", "", "", ""})
	equal(t, text(out.Column(1)), []string{"", "2", "", "", ""})
	want := map[string]int64{"ratio/float.nan": 1, "ratio/float.infinity": 2, "small/float.nan": 1}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %d, want %d", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("alterations: got %v, want %v", got, want)
	}
	if n := out.Column(0).NullN(); n != 4 {
		t.Errorf("null count: got %d, want 4", n)
	}
}

func TestSourceThatNeverEmitsSpecialsSkipsTheScan(t *testing.T) {
	schema := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "ratio", Logical: rowmodel.LogicalFloat64}}}
	from := profile(rowmodel.LogicalFloat64, conform.Float{})
	plan, err := conform.Compile(schema, from, profile(rowmodel.LogicalFloat64, conform.Float{}))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Fatal("a source that emits no special value needs no float step")
	}
}

func TestDecimalNarrowsAndRounds(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{
		rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 6, Native: "numeric(12,6)", Nullable: true},
		[]any{"1.250000", "1.234565", "-1.234565", "999999.999999", "123456.000000", nil},
	})
	// Six whole digits stay, so the scale gives way: decimal(8,2).
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 8, MaxScale: 4}))
	if err != nil {
		t.Fatal(err)
	}
	landed := plan.Schema().Fields[0]
	if landed.Precision != 8 || landed.Scale != 2 || landed.Native != "" {
		t.Fatalf("landed as %+v, want decimal(8,2) with no native spelling", landed)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"1.25", "1.23", "-1.23", "", "123456.00", ""})
	if got["amount/decimal.scale"] != 3 || got["amount/decimal.overflow"] != 1 {
		t.Errorf("alterations: got %v", got)
	}
	if dt := out.Schema().Field(0).Type.(*arrow.Decimal128Type); dt.Precision != 8 || dt.Scale != 2 {
		t.Errorf("stored as %s", dt)
	}
}

func TestDecimalRoundsHalfAwayFromZero(t *testing.T) {
	mem := checked(t)

	fixed, fixedRec := record(t, mem, column{
		rowmodel.Field{Name: "v", Logical: rowmodel.LogicalDecimal, Precision: 6, Scale: 3, Nullable: true},
		[]any{"0.125", "-0.125", "0.124", "9.995"},
	})
	unbounded, textRec := record(t, mem, column{
		rowmodel.Field{Name: "v", Logical: rowmodel.LogicalDecimal, Nullable: true},
		[]any{"0.125", "-0.125", "0.124", "9.995"},
	})
	want := []string{"0.13", "-0.13", "0.12", "10.00"}

	plan, err := conform.Compile(fixed, conform.Profile{}, profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 38, MaxScale: 2}))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := apply(t, mem, plan, fixedRec)
	equal(t, text(out.Column(0)), want)

	plan, err = conform.Compile(unbounded, conform.Profile{}, profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 38, MaxScale: 38, DefaultPrecision: 10, DefaultScale: 2}))
	if err != nil {
		t.Fatal(err)
	}
	out, _ = apply(t, mem, plan, textRec)
	equal(t, text(out.Column(0)), want)
}

func TestUnboundedDecimalLandsAtTheDefault(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{
		rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Native: "numeric", Nullable: true},
		[]any{"12.5", "NaN", "-Infinity", "0.0000000004", "0.0000000005", "1e3", "12345678901234567890123456789012", "-0", nil, "00012.500"},
	})
	to := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 38, MaxScale: 38, DefaultPrecision: 38, DefaultScale: 9})
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	if f := plan.Schema().Fields[0]; f.Precision != 38 || f.Scale != 9 {
		t.Fatalf("landed as %+v, want decimal(38,9)", f)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{
		"12.500000000", "", "", "0.000000000", "0.000000001", "1000.000000000", "", "0.000000000", "", "12.500000000",
	})
	want := map[string]int64{"amount/decimal.nan": 1, "amount/decimal.infinity": 1, "amount/decimal.scale": 2, "amount/decimal.overflow": 1}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %d, want %d", k, got[k], v)
		}
	}
	if _, ok := out.Column(0).(*array.Decimal128); !ok {
		t.Errorf("stored as %s, want decimal128", out.Column(0).DataType())
	}
}

func TestWideDecimalStaysTextAndKeepsUnalteredValuesVerbatim(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{
		rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true},
		[]any{"1.50", "NaN", "0.1234567890123456789012345678905", "-99.5"},
	})
	// MySQL's shape: no unbounded decimal, 65 digits, no special values.
	to := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 65, MaxScale: 30, DefaultPrecision: 65, DefaultScale: 30})
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"1.50", "", "0.123456789012345678901234567891", "-99.5"})
	if got["amount/decimal.nan"] != 1 || got["amount/decimal.scale"] != 1 {
		t.Errorf("alterations: got %v", got)
	}
}

func TestDecimalSpecialsLeaveStringColumnsAlone(t *testing.T) {
	mem := checked(t)
	values := []any{"nan", "+NaN", "-Infinity", "+inf", "INFINITY", "12.30", nil}
	schema, rec := record(t, mem,
		column{nullable("amount", rowmodel.LogicalDecimal), values},
		column{nullable("label", rowmodel.LogicalString), values},
	)
	to := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 65, MaxScale: 30, DefaultPrecision: 65, DefaultScale: 30})
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	if out.Column(0).NullN() != 6 || out.Column(0).ValueStr(5) != "12.30" || out.Column(1) != rec.Column(1) {
		t.Fatal("expected only decimal special values to become null")
	}
	if len(got) != 2 || got["amount/decimal.nan"] != 2 || got["amount/decimal.infinity"] != 3 {
		t.Fatalf("alterations: %v", got)
	}
	schema.Fields[0].Nullable = false
	required, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = required.Apply(mem, rec)
	var violation *conform.ViolationError
	if !errors.As(err, &violation) || violation.Cause != conform.CauseNotNull || violation.Column != "amount" {
		t.Fatalf("expected a NOT NULL violation on amount, got %v", err)
	}
}

func TestUnboundedDecimalKeepsSpecialsTheDestinationHolds(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{
		rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true},
		[]any{"1.5", "NaN", "Infinity"},
	})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalDecimal, conform.Decimal{Unbounded: true, NaN: true}))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"1.5", "NaN", ""})
	if got["amount/decimal.infinity"] != 1 || len(got) != 1 {
		t.Errorf("alterations: got %v", got)
	}
}

func TestTemporalRange(t *testing.T) {
	mem := checked(t)

	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "born", Logical: rowmodel.LogicalDate, Nullable: true}, []any{day(1, 1, 1), day(0, 12, 31), day(9999, 12, 31), day(10000, 1, 1), nil}},
		column{rowmodel.Field{Name: "seen", Logical: rowmodel.LogicalTimestampTZ, Nullable: true}, []any{day(2024, 5, 1), day(-44, 3, 15), day(9999, 12, 31).Add(24*time.Hour - time.Microsecond), day(10000, 1, 1), nil}},
	)
	bound := conform.Temporal{Min: new(day(1, 1, 1)), Max: new(day(9999, 12, 31).Add(24*time.Hour - time.Nanosecond))}
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalDate:        {bound},
		rowmodel.LogicalTimestampTZ: {bound},
	}}
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	born, seen := out.Column(0), out.Column(1)
	for i, valid := range []bool{true, false, true, false, false} {
		if born.IsValid(i) != valid {
			t.Errorf("born[%d]: valid=%v, want %v", i, born.IsValid(i), valid)
		}
		if seen.IsValid(i) != valid {
			t.Errorf("seen[%d]: valid=%v, want %v", i, seen.IsValid(i), valid)
		}
	}
	if got["born/temporal.range"] != 2 || got["seen/temporal.range"] != 2 {
		t.Errorf("alterations: got %v", got)
	}

	// A source that stays inside the range needs no check on that column.
	inside := profile(rowmodel.LogicalDate, conform.Temporal{Min: new(day(1000, 1, 1)), Max: new(day(9999, 12, 31))})
	plan, err = conform.Compile(schema, inside, to)
	if err != nil {
		t.Fatal(err)
	}
	_, got = apply(t, mem, plan, rec)
	if got["born/temporal.range"] != 0 || got["seen/temporal.range"] != 2 {
		t.Errorf("alterations with a bounded source: got %v", got)
	}
}

func TestTemporalInfinitySentinelsAreExemptFromTheRange(t *testing.T) {
	mem := checked(t)

	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	date := func(days int64) time.Time { return time.Unix(days*86400, 0).UTC() }
	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "born", Logical: rowmodel.LogicalDate, Nullable: true}, []any{date(math.MinInt32), date(math.MaxInt32), day(-5000, 1, 1)}},
		column{rowmodel.Field{Name: "seen", Logical: rowmodel.LogicalTimestamp, Nullable: true}, []any{time.UnixMicro(math.MinInt64), time.UnixMicro(math.MaxInt64), day(-5000, 1, 1)}},
	)
	for _, tc := range []struct {
		infinity bool
		valid    []bool
		nulled   int64
	}{
		{infinity: true, valid: []bool{true, true, false}, nulled: 1},
		{infinity: false, valid: []bool{false, false, false}, nulled: 3},
	} {
		bound := conform.Temporal{Min: new(day(-4712, 1, 1)), Infinity: tc.infinity}
		to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
			rowmodel.LogicalDate:      {bound},
			rowmodel.LogicalTimestamp: {bound},
		}}
		plan, err := conform.Compile(schema, conform.Profile{}, to)
		if err != nil {
			t.Fatal(err)
		}
		out, got := apply(t, mem, plan, rec)
		for i, valid := range tc.valid {
			if out.Column(0).IsValid(i) != valid || out.Column(1).IsValid(i) != valid {
				t.Errorf("infinity=%v row %d: born valid=%v seen valid=%v, want %v", tc.infinity, i, out.Column(0).IsValid(i), out.Column(1).IsValid(i), valid)
			}
		}
		if got["born/temporal.range"] != tc.nulled || got["seen/temporal.range"] != tc.nulled {
			t.Errorf("infinity=%v alterations: got %v, want %d each", tc.infinity, got, tc.nulled)
		}
	}
}

func TestLandsAsWidensWithoutCounting(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "qty", Logical: rowmodel.LogicalInt16, Native: "smallint", Nullable: true}, []any{int16(-7), nil, int16(math.MaxInt16)}},
		column{rowmodel.Field{Name: "id", Logical: rowmodel.LogicalUUID}, []any{"6f1c1c62-0d0a-4c57-9d3e-0a4a3a1d2b11", "6f1c1c62-0d0a-4c57-9d3e-0a4a3a1d2b12", "6f1c1c62-0d0a-4c57-9d3e-0a4a3a1d2b13"}},
	)
	schema.PrimaryKey = []string{"id"}
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalInt16: {conform.LandsAs{Logical: rowmodel.LogicalInt32}},
		rowmodel.LogicalUUID:  {conform.LandsAs{Logical: rowmodel.LogicalString}},
	}}
	// Lossless changes apply in Enforce mode and on a key column.
	plan, err := conform.Compile(schema, conform.Profile{}, to, conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	if len(got) != 0 {
		t.Errorf("a lossless step must count nothing, got %v", got)
	}
	if _, ok := out.Column(0).(*array.Int32); !ok {
		t.Errorf("qty stored as %s, want int32", out.Column(0).DataType())
	}
	equal(t, text(out.Column(0)), []string{"-7", "", "32767"})
	fields := plan.Schema().Fields
	if fields[0].Logical != rowmodel.LogicalInt32 || fields[1].Logical != rowmodel.LogicalString {
		t.Errorf("landed as %q and %q", fields[0].Logical, fields[1].Logical)
	}
	if got := arrowbatch.LogicalOf(out.Schema().Field(1)); got != rowmodel.LogicalString {
		t.Errorf("id metadata says %q", got)
	}
}

func TestLandsAsChainsIntoTheNewTypesBounds(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat32, Nullable: true}, []any{float32(1.5), float32(math.NaN())}})
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalFloat32: {conform.LandsAs{Logical: rowmodel.LogicalFloat64}},
		rowmodel.LogicalFloat64: {conform.Float{}},
	}}
	// The source guarantees finite float64 values, but its float32 values can be NaN.
	from := profile(rowmodel.LogicalFloat64, conform.Float{})
	plan, err := conform.Compile(schema, from, to)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"1.5", ""})
	if got["ratio/float.nan"] != 1 {
		t.Errorf("alterations: got %v", got)
	}
}

func TestTypeConversionCycleFailsCompile(t *testing.T) {
	schema := rowmodel.Schema{Fields: []rowmodel.Field{nullable("id", rowmodel.LogicalUUID)}}
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalUUID:   {conform.LandsAs{Logical: rowmodel.LogicalString}},
		rowmodel.LogicalString: {conform.LandsAs{Logical: rowmodel.LogicalUUID}},
	}}
	if _, err := conform.Compile(schema, conform.Profile{}, to); err == nil {
		t.Fatal("accepted a cycle in destination types")
	}
}

func TestLossyLandsAsIsRefused(t *testing.T) {
	schema := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "n", Logical: rowmodel.LogicalInt64}}}
	_, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalInt64, conform.LandsAs{Logical: rowmodel.LogicalInt32}))
	if err == nil {
		t.Fatal("int64 cannot land as int32 without loss")
	}
}

func TestViolations(t *testing.T) {
	nan := []any{1.5, math.NaN()}
	to := profile(rowmodel.LogicalFloat64, conform.Float{})
	cases := []struct {
		name  string
		field rowmodel.Field
		key   bool
		mode  conform.Mode
		cause string
	}{
		{"disabled", rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true}, false, conform.Enforce, conform.CauseDisabled},
		{"primary key", rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true}, true, conform.Conform, conform.CauseKey},
		{"not nullable", rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64}, false, conform.Conform, conform.CauseNotNull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mem := checked(t)

			schema, rec := record(t, mem, column{tc.field, nan})
			if tc.key {
				schema.PrimaryKey = []string{"ratio"}
			}
			plan, err := conform.Compile(schema, conform.Profile{}, to, conform.WithMode(tc.mode))
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = plan.Apply(mem, rec)
			var violation *conform.ViolationError
			if !errors.As(err, &violation) || !errors.Is(err, conform.ErrViolation) {
				t.Fatalf("got %v, want a violation", err)
			}
			if violation.Cause != tc.cause || violation.Column != "ratio" || violation.Rule != conform.RuleFloatNaN || violation.Values != 1 || violation.Resource != "orders" {
				t.Errorf("violation: %+v", violation)
			}
		})
	}
}

func TestEnforceAcceptsValuesThatFit(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true}, []any{"12.5", "7"}})
	to := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 38, MaxScale: 38, DefaultPrecision: 38, DefaultScale: 9})
	plan, err := conform.Compile(schema, conform.Profile{}, to, conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"12.500000000", "7.000000000"})
	if len(got) != 0 {
		t.Errorf("alterations: got %v", got)
	}
}

func TestAdmitAppliesThePlansPolicyToSourceAlterations(t *testing.T) {
	schema := rowmodel.Schema{Resource: "orders", Fields: []rowmodel.Field{{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2}}}
	flagged := []conform.ColumnAlteration{{Column: "amount", Alteration: conform.Alteration{Rule: conform.RuleDecimalNaN, Action: conform.ActionNull, Values: 3}}}

	plan, err := conform.Compile(schema, conform.Profile{}, conform.Profile{})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Admit(flagged); !errors.Is(err, conform.ErrViolation) {
		t.Fatalf("NOT NULL flag admitted: %v", err)
	}
	schema.Fields[0].Nullable = true
	plan, err = conform.Compile(schema, conform.Profile{}, conform.Profile{})
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Admit(flagged); err != nil {
		t.Fatalf("a conforming plan admits a source alteration: %v", err)
	}
	plan, err = conform.Compile(schema, conform.Profile{}, conform.Profile{}, conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	if err := plan.Admit(flagged); !errors.Is(err, conform.ErrViolation) {
		t.Fatalf("got %v, want a violation", err)
	}
}

func TestPassThroughColumnsAndBadInput(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true}, []any{math.NaN()}},
		column{rowmodel.Field{Name: "_audit", Logical: rowmodel.LogicalString}, []any{"run-1"}},
	)
	compiled := schema.Clone()
	compiled.Fields = compiled.Fields[:1]
	plan, err := conform.Compile(compiled, conform.Profile{}, profile(rowmodel.LogicalFloat64, conform.Float{}))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := apply(t, mem, plan, rec)
	if out.NumCols() != 2 || out.Column(1) != rec.Column(1) {
		t.Fatal("a column past the compiled schema must pass through, shared")
	}

	compiled.Fields[0].Name = "other"
	plan, err = conform.Compile(compiled, conform.Profile{}, profile(rowmodel.LogicalFloat64, conform.Float{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Apply(mem, rec); err == nil {
		t.Fatal("a record built from another schema must be refused")
	}
}

func TestMalformedDecimalTextLandsAsNull(t *testing.T) {
	mem := checked(t)

	bad := []any{"", "abc", "1.2.3", "1e", "e5", "1e999999999x", "--1"}
	schema, rec := record(t, mem, column{rowmodel.Field{Name: "amount", Logical: rowmodel.LogicalDecimal, Nullable: true}, bad})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalDecimal, conform.Decimal{DefaultPrecision: 38, DefaultScale: 9}))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	if out.Column(0).NullN() != len(bad) || got["amount/decimal.invalid"] != int64(len(bad)) {
		t.Errorf("nulls=%d alterations=%v, want every value nulled as decimal.invalid", out.Column(0).NullN(), got)
	}
}

type customBound struct{}

func (customBound) Kind() conform.Kind { return "test.custom" }

func TestUnregisteredKindFailsCompile(t *testing.T) {
	schema := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "s", Logical: rowmodel.LogicalString}}}
	if _, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalString, customBound{})); err == nil {
		t.Fatal("a constraint with no rule must fail the compile")
	}
}

func TestLiveLengthChangesMetadataWithoutCopyingValues(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("label", rowmodel.LogicalString), []any{"ok"}})
	dest := schema.Clone()
	dest.Fields[0].Length = 50
	bounds := profile(rowmodel.LogicalString, conform.Text{MaxChars: 50})
	plan, err := conform.Compile(schema, bounds, bounds, conform.WithDestination(dest))
	if err != nil {
		t.Fatal(err)
	}
	if plan.Identity() {
		t.Fatal("a changed field must update the Arrow schema")
	}
	out, changes := apply(t, mem, plan, rec)
	got, err := arrowbatch.FieldOf(out.Schema().Field(0))
	if err != nil || got != dest.Fields[0] || out.Column(0) != rec.Column(0) || len(changes) != 0 {
		t.Fatalf("field = %+v, changes = %v, err = %v", got, changes, err)
	}
}

func TestLiveColumns(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "units", Logical: rowmodel.LogicalInt64, Nullable: true}, []any{int64(-32768), int64(32768), nil}},
		column{rowmodel.Field{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true}, []any{1.25, 0.1, math.MaxFloat64}},
		column{rowmodel.Field{Name: "at", Logical: rowmodel.LogicalTimestamp, Nullable: true}, []any{time.UnixMicro(-1), time.UnixMicro(1000), nil}},
		column{rowmodel.Field{Name: "label", Logical: rowmodel.LogicalString, Nullable: true}, []any{"é\x00🌎a", "éa", nil}},
		column{rowmodel.Field{Name: "data", Logical: rowmodel.LogicalBytes, Nullable: true}, []any{[]byte("ab"), []byte("abc"), nil}},
		column{rowmodel.Field{Name: "money", Logical: rowmodel.LogicalDecimal, Nullable: true, Precision: 38, Scale: 0}, []any{"1", "99999999999999999999999999999999999999", nil}})
	dst := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "units", Logical: rowmodel.LogicalInt16, Nullable: true},
		{Name: "ratio", Logical: rowmodel.LogicalFloat32, Nullable: true},
		{Name: "at", Logical: rowmodel.LogicalTimestamp, Resolution: 1000, Nullable: true},
		{Name: "label", Logical: rowmodel.LogicalString, Length: 2, Nullable: true},
		{Name: "data", Logical: rowmodel.LogicalBytes, Length: 2, Nullable: true},
		{Name: "money", Logical: rowmodel.LogicalDecimal, Precision: 38, Scale: 2, Nullable: true},
	}}
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalInt64: {conform.Number{}}, rowmodel.LogicalFloat64: {conform.Number{}},
		rowmodel.LogicalTimestamp: {conform.Resolution{}}, rowmodel.LogicalString: {conform.Text{}},
		rowmodel.LogicalBytes: {conform.Binary{}}, rowmodel.LogicalDecimal: {conform.Decimal{}},
	}}
	plan, err := conform.Compile(schema, conform.Profile{}, to, conform.WithDestination(dst))
	if err != nil {
		t.Fatal(err)
	}
	out, changes, err := plan.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	equal(t, text(out.Column(0)), []string{"-32768", "", ""})
	equal(t, text(out.Column(3)), []string{"é🌎", "éa", ""})
	equal(t, text(out.Column(5)), []string{"1.00", "", ""})
	if out.Column(2).(*array.Timestamp).Value(0) != -1000 || !out.Column(1).IsNull(2) || !out.Column(4).IsNull(1) {
		t.Fatal("incorrect narrowing")
	}
	got := counts(changes)
	for _, key := range []string{"units/integer.range", "ratio/float.precision", "ratio/float.range", "at/temporal.precision", "label/text.length", "label/text.nul", "data/binary.length", "money/decimal.overflow"} {
		if got[key] != 1 {
			t.Errorf("%s: %v", key, got)
		}
	}
	var distinct int64
	for _, change := range changes {
		distinct += change.Values - change.Repeated
	}
	if distinct != 7 {
		t.Fatalf("distinct %d: %+v", distinct, changes)
	}
	// Exclude the existing null so every violation comes from narrowing 32768.
	narrow := rec.NewSlice(0, 2)
	defer narrow.Release()
	for _, cause := range []string{conform.CauseKey, conform.CauseNotNull, conform.CauseDisabled} {
		live := dst.Clone()
		var opts []conform.Option
		switch cause {
		case conform.CauseKey:
			live.PrimaryKey = []string{"units"}
		case conform.CauseNotNull:
			live.Fields[0].Nullable = false
		case conform.CauseDisabled:
			opts = append(opts, conform.WithMode(conform.Enforce))
		}
		opts = append(opts, conform.WithDestination(live))
		strict, err := conform.Compile(schema, conform.Profile{}, to, opts...)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = strict.Apply(mem, narrow)
		var violation *conform.ViolationError
		if !errors.As(err, &violation) || violation.Cause != cause || violation.Rule != conform.RuleIntegerRange || violation.Column != "units" {
			t.Fatalf("want integer narrowing violation for %s, got %v", cause, err)
		}
	}
}

func TestHistoryPreservesSourceProtections(t *testing.T) {
	mem := checked(t)
	source, rec := record(t, mem, column{rowmodel.Field{Name: "v", Logical: rowmodel.LogicalFloat64}, []any{math.NaN()}})
	for _, cause := range []string{conform.CauseNotNull, conform.CauseKey} {
		if cause == conform.CauseKey {
			source.PrimaryKey = []string{"v"}
		}
		plan, err := conform.Compile(rowmodel.AsCDCAppendHistory(source), conform.Profile{}, profile(rowmodel.LogicalFloat64, conform.Float{}), conform.WithSourceSchema(source))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = plan.Apply(mem, rec)
		var violation *conform.ViolationError
		if !errors.As(err, &violation) || violation.Cause != cause {
			t.Fatalf("want %s, got %v", cause, err)
		}
	}
}

func TestColumnLimitsAndKeyAliases(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "label", Logical: rowmodel.LogicalString, Nullable: true}, []any{"a🌎", "🌎a"}},
		column{rowmodel.Field{Name: "status", Logical: rowmodel.LogicalString, Nullable: true}, []any{"live", "gone"}},
		column{rowmodel.Field{Name: "quantity", Logical: rowmodel.LogicalInt64, Nullable: true}, []any{int64(-1), int64(255)}})
	live := conform.Destination{Schema: schema.Clone(), FoldNames: true}
	live.Fields[0].Name = "Label"
	live.Add("Label", conform.Text{MaxUTF16: 2})
	live.Add("status", conform.Enum{Labels: []string{"live"}})
	live.Add("quantity", conform.IntegerRange{Min: 0, Max: 255})
	plan, err := conform.Compile(schema, conform.Profile{}, conform.Profile{}, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"a", "🌎"})
	equal(t, text(out.Column(1)), []string{"live", ""})
	equal(t, text(out.Column(2)), []string{"", "255"})
	if got["label/text.length"] != 2 || got["status/enum.invalid"] != 1 || got["quantity/integer.range"] != 1 {
		t.Fatal(got)
	}
	live.PrimaryKey = []string{"Label"}
	plan, err = conform.Compile(schema, conform.Profile{}, conform.Profile{}, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = plan.Apply(mem, rec)
	if !errors.Is(err, conform.ErrViolation) {
		t.Fatalf("aliased key: %v", err)
	}
}

func TestDecimalSignedCoefficient(t *testing.T) {
	mem := checked(t)
	to := profile(rowmodel.LogicalDecimal, conform.Decimal{Int64At19: true, FixedPrecision: 19, FixedScale: 0})
	for _, precision := range []int{0, 19} {
		schema, rec := record(t, mem, column{rowmodel.Field{Name: "v", Logical: rowmodel.LogicalDecimal, Precision: precision, Nullable: true}, []any{"9223372036854775807", "9223372036854775808", "-9223372036854775808", "-9223372036854775809"}})
		plan, err := conform.Compile(schema, conform.Profile{}, to)
		if err != nil {
			t.Fatal(err)
		}
		out, got := apply(t, mem, plan, rec)
		equal(t, text(out.Column(0)), []string{"9223372036854775807", "", "-9223372036854775808", ""})
		if got["v/decimal.overflow"] != 2 {
			t.Fatal(got)
		}
	}
}

type customElementRule struct{}

func (customElementRule) Kind() conform.Kind { return customBound{}.Kind() }
func (customElementRule) Plan(rowmodel.Field, conform.Constraint, conform.Constraint) (conform.Step, error) {
	return nil, nil
}

func TestElementRulesUseClonedRegistry(t *testing.T) {
	base := conform.Rules()
	custom := base.Clone()
	custom.Register(customElementRule{})
	dst := profile(rowmodel.LogicalArray, conform.Elements{Logical: rowmodel.LogicalString, Bound: customBound{}, Decode: func(memory.Allocator, string) (arrow.Array, func(arrow.Array) (string, error), error) {
		panic("planning must not decode")
	}})
	schema := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "a", Logical: rowmodel.LogicalArray}}}
	if _, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithRules(custom)); err != nil {
		t.Fatal(err)
	}
	if _, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithRules(base)); err == nil {
		t.Fatal("the custom rule leaked to the original registry")
	}
}
