package conform_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestDefaultDecimalBounds(t *testing.T) {
	f := nullable("amount", rowmodel.LogicalDecimal)
	schema := rowmodel.Schema{Fields: []rowmodel.Field{f}}
	for _, tc := range []struct {
		prec, scale int
		valid       bool
	}{
		{10, 4, false},
		{9, 2, false},
		{8, 3, false},
		{1, 2, false},
		{8, -1, false},
		{8, 2, true},
	} {
		dst := conform.Decimal{MaxPrecision: 8, MaxScale: 2, DefaultPrecision: tc.prec, DefaultScale: tc.scale}
		p, err := conform.Compile(schema, conform.Profile{}, profile(f.Logical, dst))
		if (err == nil) != tc.valid {
			t.Errorf("default (%d,%d): %v", tc.prec, tc.scale, err)
		}
		if err == nil {
			if got := p.Schema().Fields[0]; got.Precision != tc.prec || got.Scale != tc.scale {
				t.Errorf("unexpected default shape: %+v", got)
			}
		}
	}
}

func TestDecimalSpecialSpellings(t *testing.T) {
	mem := checked(t)
	f := nullable("amount", rowmodel.LogicalDecimal)
	schema, rec := record(t, mem, column{f, []any{"+NaN", "-NaN", "nan", "NaN", "+Inf", "-inf", "INFINITY", "1.25"}})
	values := text(rec.Column(0))
	numeric := conform.Decimal{Unbounded: true, NaN: true, Infinity: true}
	verbatim := conform.Decimal{Text: true}
	for _, from := range []conform.Profile{{}, profile(f.Logical, verbatim)} {
		for _, dst := range []conform.Decimal{numeric, verbatim} {
			p, err := conform.Compile(schema, from, profile(f.Logical, dst), conform.WithMode(conform.Enforce))
			if err != nil {
				t.Fatal(err)
			}
			out, changes := apply(t, mem, p, rec)
			if len(changes) != 0 || out.Column(0).NullN() != 0 {
				t.Fatalf("unexpected loss: %v", changes)
			}
			want := values
			if !dst.Text {
				want = []string{"NaN", "NaN", "NaN", "NaN", "Infinity", "-Infinity", "Infinity", "1.25"}
			}
			equal(t, text(out.Column(0)), want)
		}
	}
	dst := profile(f.Logical, conform.Decimal{Unbounded: true})
	p, err := conform.Compile(schema, profile(f.Logical, verbatim), dst)
	if err != nil {
		t.Fatal(err)
	}
	out, changes := apply(t, mem, p, rec)
	if out.Column(0).NullN() != 7 || changes["amount/decimal.nan"] != 4 || changes["amount/decimal.infinity"] != 3 {
		t.Fatalf("unsupported specials: %v", changes)
	}
}

func TestDecimalScaleLowerBound(t *testing.T) {
	mem := checked(t)
	f := nullable("v", rowmodel.LogicalDecimal)
	f.Precision, f.Scale = 5, -6
	schema, rec := record(t, mem, column{f, []any{decimal128.FromI64(12345)}})
	for _, tc := range []struct {
		maxPrec, maxScale int
		prec, scale       int
		coefficient       int64
	}{
		{10, 2, 9, -2, 123450000},
		{11, 0, 11, 0, 12345000000},
		{0, 0, 5, -6, 12345},
	} {
		dst := profile(f.Logical, conform.Decimal{AnyScale: true, MaxPrecision: tc.maxPrec, MaxScale: tc.maxScale})
		p, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithMode(conform.Enforce))
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Schema().Fields[0]; got.Precision != tc.prec || got.Scale != tc.scale {
			t.Errorf("%+v: landed as (%d,%d)", tc, got.Precision, got.Scale)
		}
		out, changes := apply(t, mem, p, rec)
		if len(changes) != 0 || out.Column(0).(*array.Decimal128).Value(0) != decimal128.FromI64(tc.coefficient) {
			t.Errorf("%+v: unexpected fit %v, changes %v", tc, out.Column(0), changes)
		}
	}
}

func TestExtremeDecimalExponents(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("v", rowmodel.LogicalDecimal), []any{
		"1e-100001", "1e-999999999999999999999", "1e999999999", "0e999999999", "15e1", "125e-3",
	}})
	dst := profile(rowmodel.LogicalDecimal, conform.Decimal{DefaultPrecision: 10, DefaultScale: 2})
	plan, err := conform.Compile(schema, conform.Profile{}, dst)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"0.00", "0.00", "", "0.00", "150.00", "0.13"})
	if len(got) != 2 || got["v/decimal.scale"] != 3 || got["v/decimal.overflow"] != 1 {
		t.Fatal(got)
	}
}

func TestExtremeFixedScaleDelta(t *testing.T) {
	mem := checked(t)
	f := nullable("amount", rowmodel.LogicalDecimal)
	f.Precision, f.Scale = 6, math.MinInt32
	schema, rec := record(t, mem, column{f, []any{decimal128.FromI64(1), decimal128.Num{}}})
	dst := profile(f.Logical, conform.Decimal{FixedPrecision: 10, FixedScale: 2})
	plan, err := conform.Compile(schema, conform.Profile{}, dst)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"", "0.00"})
	if len(got) != 1 || got["amount/decimal.overflow"] != 1 {
		t.Fatal(got)
	}
}

func TestPlainDecimalExpansionBudget(t *testing.T) {
	mem := checked(t)
	values := make([]any, 100)
	for i := range values {
		values[i] = "1e-100000"
	}
	schema, rec := record(t, mem, column{nullable("a", rowmodel.LogicalDecimal), values},
		column{nullable("b", rowmodel.LogicalDecimal), values})
	for _, exponent := range []bool{true, false} {
		dst := profile(rowmodel.LogicalDecimal, conform.Decimal{Unbounded: true, Exponent: exponent})
		plan, err := conform.Compile(schema, conform.Profile{}, dst)
		if err != nil {
			t.Fatal(err)
		}
		if exponent {
			out, changes := apply(t, mem, plan, rec)
			if len(changes) != 0 || out.Column(0).ValueStr(0) != "1e-100000" {
				t.Fatal("exponent notation should pass through")
			}
			continue
		}
		out, _, err := plan.Apply(mem, rec)
		if out != nil {
			out.Release()
		}
		if err == nil || !strings.Contains(err.Error(), "decimal expansion") {
			t.Fatalf("expected a shared batch limit, got %v", err)
		}
	}
}

func TestTextDecimalsPreserveSpellingAndExtremeScales(t *testing.T) {
	mem := checked(t)
	f := nullable("amount", rowmodel.LogicalDecimal)
	f.Precision, f.Scale = 50, -2
	schema, rec := record(t, mem, column{f, []any{"1e60", "+NaN", "not a number"}})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(f.Logical, conform.Decimal{Text: true}))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	if len(got) != 0 || out.Column(0) != rec.Column(0) {
		t.Fatalf("verbatim values were rewritten: %v", got)
	}
	f.Precision, f.Scale, f.DecimalAsText = 2, 50, true
	schema, rec = record(t, mem, column{f, []any{"0", "1e-50", "1"}})
	plan, err = conform.Compile(schema, conform.Profile{}, profile(f.Logical, conform.Decimal{AnyScale: true}))
	if err != nil {
		t.Fatal(err)
	}
	out, got = apply(t, mem, plan, rec)
	if out.Column(0).DataType().ID() != arrow.STRING || got["amount/decimal.overflow"] != 1 {
		t.Fatal(got)
	}
	equal(t, text(out.Column(0)), []string{"0", "0." + strings.Repeat("0", 49) + "1", ""})
}

func TestRangeAfterResolution(t *testing.T) {
	mem := checked(t)
	f := nullable("t", rowmodel.LogicalTimestamp)
	schema, rec := record(t, mem, column{f, []any{time.UnixMicro(-1), time.UnixMicro(0)}})
	bound := conform.Temporal{Min: new(time.UnixMicro(-1))}
	tick := conform.Resolution{Micros: 1000}
	for _, dst := range []conform.Profile{profile(f.Logical, bound, tick), profile(f.Logical, tick, bound)} {
		plan, err := conform.Compile(schema, profile(f.Logical, bound), dst)
		if err != nil {
			t.Fatal(err)
		}
		out, got := apply(t, mem, plan, rec)
		if !out.Column(0).IsNull(0) || out.Column(0).IsNull(1) || got["t/temporal.range"] != 1 || got["t/temporal.precision"] != 1 {
			t.Fatal(got)
		}
	}
}

func TestTemporalUnreachableBounds(t *testing.T) {
	mem := checked(t)
	f := nullable("t", rowmodel.LogicalTimestamp)
	schema, rec := record(t, mem, column{f, []any{time.UnixMicro(0), time.UnixMicro(math.MaxInt64), time.UnixMicro(math.MinInt64)}})
	future, past := time.Unix(10000000000000, 0), time.Unix(-10000000000000, 0)
	for _, bounds := range []conform.Temporal{{Min: &future}, {Max: &past}, {Min: &past, Max: &future}} {
		bounds.Infinity = true
		plan, err := conform.Compile(schema, conform.Profile{}, profile(f.Logical, bounds))
		if err != nil {
			t.Fatal(err)
		}
		out, _ := apply(t, mem, plan, rec)
		if out.Column(0).IsNull(0) != (bounds.Min == &future || bounds.Max == &past) || out.Column(0).IsNull(1) || out.Column(0).IsNull(2) {
			t.Fatalf("wrong finite range or infinity for %+v", bounds)
		}
	}
}

func TestTimeBoundsRoundInward(t *testing.T) {
	mem := checked(t)
	f := nullable("t", rowmodel.LogicalTime)
	us := time.Microsecond
	schema, rec := record(t, mem, column{f, []any{-2 * us, -us, us, 2 * us}})
	for _, tc := range []struct {
		bounds conform.Time
		valid  int
	}{
		{conform.Time{Min: 1500, Max: 2000}, 3},
		{conform.Time{Min: -2000, Max: -1500}, 0},
	} {
		plan, err := conform.Compile(schema, conform.Profile{}, profile(f.Logical, tc.bounds))
		if err != nil {
			t.Fatal(err)
		}
		out, _ := apply(t, mem, plan, rec)
		if out.Column(0).NullN() != 3 || out.Column(0).IsNull(tc.valid) {
			t.Fatalf("bounds %+v produced %v", tc.bounds, out.Column(0))
		}
	}
}

func TestTextRepairAndOverlaps(t *testing.T) {
	mem := checked(t)
	f := nullable("s", rowmodel.LogicalString)
	schema, rec := record(t, mem, column{f, []any{"\xff", "a"}})
	from := profile(f.Logical, conform.Text{MaxBytes: 1, InvalidUTF8: true})
	plan, err := conform.Compile(schema, from, profile(f.Logical, conform.Text{MaxBytes: 1}))
	if err != nil {
		t.Fatal(err)
	}
	out, counts := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"", "a"})
	if !out.Column(0).IsValid(0) {
		t.Fatal("expected a valid empty string after repair and truncation")
	}
	if counts["s/text.encoding"] != 1 || counts["s/text.length"] != 1 {
		t.Fatal(counts)
	}
	schema, rec = record(t, mem, column{f, []any{"ab\x00", " \xff", "ab"}})
	plan, err = conform.Compile(schema, conform.Profile{}, profile(f.Logical, conform.Text{MaxChars: 1, TrimSpaces: true}))
	if err != nil {
		t.Fatal(err)
	}
	out, changes, err := plan.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	repeated := map[string]int64{}
	for _, a := range changes {
		repeated[a.Rule] = a.Repeated
	}
	if len(changes) != 4 || repeated[conform.RuleTextLength] != 2 || repeated[conform.RuleTextSpaces] != 1 {
		t.Fatal(changes)
	}
}

func TestArrayOverlapAndLosslessEncoding(t *testing.T) {
	mem := checked(t)
	f := nullable("a", rowmodel.LogicalArray)
	decode := func(mem memory.Allocator, v string) (arrow.Array, func(arrow.Array) (string, error), error) {
		b := array.NewStringBuilder(mem)
		defer b.Release()
		b.AppendValues(strings.Split(v, ","), nil)
		return b.NewArray(), func(a arrow.Array) (string, error) {
			return strings.Join(text(a), ","), nil
		}, nil
	}
	schema, rec := record(t, mem, column{f, []any{"ab,x\x00,cd"}})
	e := conform.Elements{Logical: rowmodel.LogicalString, Bound: conform.Text{MaxChars: 1}, Decode: decode}
	plan, err := conform.Compile(schema, conform.Profile{}, profile(f.Logical, e))
	if err != nil {
		t.Fatal(err)
	}
	out, changes, err := plan.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if len(changes) != 2 || changes[0].Values != 1 || changes[1].Values != 1 || changes[0].Repeated+changes[1].Repeated != 1 {
		t.Fatal(changes)
	}
	schema, rec = record(t, mem, column{f, []any{"1e2,3e1"}})
	e.Logical, e.Bound = rowmodel.LogicalDecimal, conform.Decimal{Unbounded: true}
	plan, err = conform.Compile(schema, conform.Profile{}, profile(f.Logical, e), conform.WithMode(conform.Enforce))
	if err != nil {
		t.Fatal(err)
	}
	fitted, got := apply(t, mem, plan, rec)
	if len(got) != 0 || fitted.Column(0).ValueStr(0) != "100,30" {
		t.Fatal(got)
	}
}

func TestJSONStorageBounds(t *testing.T) {
	mem := checked(t)
	f := nullable("doc", rowmodel.LogicalJSON)
	schema, rec := record(t, mem, column{f, []any{
		`{"n":1e1000000}`, `1e2`, `"1e1000000"`, `"\ud800"`, `"\udc00"`,
		`"\uD800\uDC00"`, `"\\ud800"`, `"\ud800\u0061"`, `[1e131071,1e-16383]`,
		`1e131072`, `1e-16384`, `{"n":[-1.2e131071]}`, `"\u0000"`,
	}})
	dst := profile(f.Logical, conform.JSON{MaxIntegerDigits: 131072, MaxFractionDigits: 16383})
	for _, from := range []conform.Profile{{}, profile(f.Logical, conform.JSON{EscapedNUL: true})} {
		plan, err := conform.Compile(schema, from, dst)
		if err != nil {
			t.Fatal(err)
		}
		out, got := apply(t, mem, plan, rec)
		for i, valid := range []bool{false, true, true, false, false, true, true, false, true, false, false, true, false} {
			if out.Column(0).IsValid(i) != valid {
				t.Errorf("doc %d: expected valid=%v", i, valid)
			}
		}
		if got["doc/json.invalid"] != 6 || got["doc/json.nul"] != 1 {
			t.Fatal(got)
		}
	}
}
