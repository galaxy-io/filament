package conform_test

import (
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func nullable(name string, logical rowmodel.LogicalType) rowmodel.Field {
	return rowmodel.Field{Name: name, Logical: logical, Nullable: true}
}

func TestExtendedLiveDecimalScale(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem,
		column{nullable("hundreds", rowmodel.LogicalDecimal), []any{"-1250", "99950", "1200", "49", "0"}},
		column{nullable("tiny", rowmodel.LogicalDecimal), []any{"0.00125", "0.00995", "0.0001", "0.00001", "0"}},
	)
	live := schema.Clone()
	live.Fields[0].Precision, live.Fields[0].Scale = 3, -2
	live.Fields[1].Precision, live.Fields[1].Scale = 2, 4
	dst := profile(rowmodel.LogicalDecimal, conform.Decimal{ExtendedScale: true})
	plan, err := conform.Compile(schema, conform.Profile{}, dst, conform.WithDestination(live))
	if err != nil {
		t.Fatal(err)
	}
	out, counts := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"-1300", "", "1200", "0", "0"})
	equal(t, text(out.Column(1)), []string{"0.0013", "", "0.0001", "0.0000", "0"})
	for _, name := range []string{"tiny", "hundreds"} {
		if counts[name+"/decimal.scale"] != 3 || counts[name+"/decimal.overflow"] != 1 {
			t.Fatal(counts)
		}
	}
}

func TestOverlappingTemporalAlterations(t *testing.T) {
	mem := checked(t)
	schema, rec := record(t, mem, column{nullable("stamp", rowmodel.LogicalTimestamp), []any{time.Unix(3, 123456000)}})
	to := profile(rowmodel.LogicalTimestamp, conform.Resolution{Micros: 1000}, conform.Temporal{Max: new(time.Unix(2, 0))})
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	out, changes, err := plan.Apply(mem, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if !out.Column(0).IsNull(0) || len(changes) != 2 || changes[0].Repeated+changes[1].Repeated != 1 {
		t.Fatal(changes)
	}
}

func TestTextDecimalIsRewrittenToPlainDigitsForANumericColumn(t *testing.T) {
	mem := checked(t)

	// A destination that parses the text, such as an unbounded numeric.
	numeric := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 1000, MaxScale: 1000, Unbounded: true, NaN: true, Infinity: true})
	schema, rec := record(t, mem, column{nullable("amount", rowmodel.LogicalDecimal), []any{"12.50", "1e3", "+.5", "-007", "NaN", "abc", nil}})
	plan, err := conform.Compile(schema, conform.Profile{}, numeric)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"12.50", "1000", "0.5", "-7", "NaN", "", ""})
	if got["amount/decimal.invalid"] != 1 || len(got) != 1 {
		t.Errorf("alterations: got %v, want one decimal.invalid", got)
	}

	// A source that emits only plain digits needs no pass over its text.
	plain := profile(rowmodel.LogicalDecimal, conform.Decimal{Unbounded: true, NaN: true, Infinity: true})
	plan, err = conform.Compile(schema, plain, numeric)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Error("a plain source into a numeric column must plan nothing")
	}
}

func TestTextStorageKeepsEverySpellingOfAWideDecimal(t *testing.T) {
	mem := checked(t)

	stored := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 38, MaxScale: 37, Text: true})
	schema, rec := record(t, mem,
		column{nullable("unbounded", rowmodel.LogicalDecimal), []any{"1e3", "NaN", "abc"}},
		column{rowmodel.Field{Name: "wide", Logical: rowmodel.LogicalDecimal, Precision: 50, Scale: 10, Nullable: true}, []any{"1.5", "Infinity", ""}},
		column{rowmodel.Field{Name: "fraction", Logical: rowmodel.LogicalDecimal, Precision: 38, Scale: 38, Nullable: true}, []any{"0.5", "0.00000000000000000000000000000000000015", nil}},
	)
	plan, err := conform.Compile(schema, conform.Profile{}, stored)
	if err != nil {
		t.Fatal(err)
	}
	landed := plan.Schema().Fields
	if landed[0].Precision != 0 || landed[1].Precision != 50 || landed[1].Scale != 10 {
		t.Errorf("text decimals moved: %+v %+v", landed[0], landed[1])
	}
	if landed[2].Precision != 37 || landed[2].Scale != 37 {
		t.Errorf("fraction lands as decimal(%d,%d), want decimal(37,37)", landed[2].Precision, landed[2].Scale)
	}
	out, got := apply(t, mem, plan, rec)
	if out.Column(0) != rec.Column(0) || out.Column(1) != rec.Column(1) {
		t.Error("a decimal stored as text must pass through, shared")
	}
	if got["fraction/decimal.scale"] != 1 || len(got) != 1 {
		t.Errorf("alterations: got %v, want one decimal.scale", got)
	}
}

func TestDecimalScaleOutsideItsPrecisionLandsAtTheEquivalentSize(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem,
		column{rowmodel.Field{Name: "hundreds", Logical: rowmodel.LogicalDecimal, Precision: 5, Scale: -2, Nullable: true}, []any{decimal128.FromI64(123), decimal128.FromI64(-7), nil}},
		column{rowmodel.Field{Name: "tiny", Logical: rowmodel.LogicalDecimal, Precision: 2, Scale: 5, Nullable: true}, []any{decimal128.FromI64(42), nil, nil}},
		column{rowmodel.Field{Name: "huge", Logical: rowmodel.LogicalDecimal, Precision: 38, Scale: -3, Nullable: true}, []any{decimal128.FromI64(9), nil, nil}},
	)
	to := profile(rowmodel.LogicalDecimal, conform.Decimal{MaxPrecision: 38, MaxScale: 38, Text: true})
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	landed := plan.Schema().Fields
	for i, want := range [][2]int{{7, 0}, {5, 5}, {41, 0}} {
		if landed[i].Precision != want[0] || landed[i].Scale != want[1] {
			t.Errorf("%s lands as decimal(%d,%d), want decimal(%d,%d)", landed[i].Name, landed[i].Precision, landed[i].Scale, want[0], want[1])
		}
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"12300", "-700", ""})
	equal(t, text(out.Column(1)), []string{"0.00042", "", ""})
	equal(t, text(out.Column(2)), []string{"9000", "", ""})
	if len(got) != 0 {
		t.Errorf("an equivalent size loses nothing, got %v", got)
	}

	// A type that holds any scale keeps the column as declared.
	plan, err = conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalDecimal, conform.Decimal{Unbounded: true, AnyScale: true, NaN: true, Infinity: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Errorf("any scale must plan nothing, lands as %+v", plan.Schema().Fields)
	}
}

func TestTextFitsLengthAndContent(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem,
		column{nullable("name", rowmodel.LogicalString), []any{"plain", "héllo wörld", "a\x00b", "bad\xffbyte", nil}},
		column{nullable("doc", rowmodel.LogicalJSON), []any{`{"a":1}`, `{"long":"value"}`, nil, nil, nil}},
	)
	to := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalString: {conform.Text{MaxBytes: 6}},
		rowmodel.LogicalJSON:   {conform.Text{MaxBytes: 8}},
	}}
	plan, err := conform.Compile(schema, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	// "héllo " is 7 bytes, so the cut falls back to the whole character before it.
	equal(t, text(out.Column(0)), []string{"plain", "héllo", "ab", "bad�", ""})
	equal(t, text(out.Column(1)), []string{`{"a":1}`, "", "", "", ""})
	want := map[string]int64{"name/text.length": 2, "name/text.nul": 1, "name/text.encoding": 1, "doc/text.length": 1}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %d, want %d (all %v)", k, got[k], v, got)
		}
	}

	// A source inside the bound needs no pass.
	from := profile(rowmodel.LogicalString, conform.Text{MaxBytes: 4})
	plan, err = conform.Compile(rowmodel.Schema{Fields: schema.Fields[:1]}, from, profile(rowmodel.LogicalString, conform.Text{MaxBytes: 6}))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Error("a source inside the text bound must plan nothing")
	}
}

func TestTextCutIsAnAlterationAKeyRefuses(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{rowmodel.Field{Name: "id", Logical: rowmodel.LogicalString}, []any{strings.Repeat("x", 10)}})
	schema.PrimaryKey = []string{"id"}
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalString, conform.Text{MaxBytes: 4}))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := plan.Apply(mem, rec); err == nil {
		t.Fatal("a key cut to fit must be a violation")
	}
}

func TestJSONThatDoesNotParseLandsAsNull(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{nullable("doc", rowmodel.LogicalJSON), []any{
		`{"a":1}`, `{"a":`, ``, `{"s":"a\u0000b"}`, `{"s":"a\\u0000b"}`, `[1,2]`, nil,
	}})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalJSON, conform.JSON{}))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	for i, valid := range []bool{true, false, false, false, true, true, false} {
		if out.Column(0).IsValid(i) != valid {
			t.Errorf("doc[%d]: valid=%v, want %v", i, out.Column(0).IsValid(i), valid)
		}
	}
	if got["doc/json.invalid"] != 2 || got["doc/json.nul"] != 1 {
		t.Errorf("alterations: got %v", got)
	}

	// A batch cut from a larger one reads its own values.
	part := rec.NewSlice(2, 6)
	defer part.Release()
	sliced, got := apply(t, mem, plan, part)
	for i, valid := range []bool{false, false, true, true} {
		if sliced.Column(0).IsValid(i) != valid {
			t.Errorf("sliced doc[%d]: valid=%v, want %v", i, sliced.Column(0).IsValid(i), valid)
		}
	}
	if got["doc/json.invalid"] != 1 || got["doc/json.nul"] != 1 {
		t.Errorf("sliced alterations: got %v", got)
	}

	// A destination that holds the escape keeps it. A declared source can
	// skip syntax validation but still needs Unicode checks.
	plan, err = conform.Compile(schema, profile(rowmodel.LogicalJSON, conform.JSON{EscapedNUL: true}), profile(rowmodel.LogicalJSON, conform.JSON{EscapedNUL: true}))
	if err != nil {
		t.Fatal(err)
	}
	accepted, _ := apply(t, mem, plan, rec)
	if accepted.Column(0).IsNull(3) {
		t.Error("escaped NUL should be preserved")
	}
}

func TestUUIDThatDoesNotParseLandsAsNull(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{nullable("id", rowmodel.LogicalUUID), []any{
		"6ba7b810-9dad-11d1-80b4-00c04fd430c8", "6BA7B8109DAD11D180B400C04FD430C8", "not-a-uuid", "", nil,
	}})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalUUID, conform.UUID{}))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	for i, valid := range []bool{true, true, false, false, false} {
		if out.Column(0).IsValid(i) != valid {
			t.Errorf("id[%d]: valid=%v, want %v", i, out.Column(0).IsValid(i), valid)
		}
	}
	if got["id/uuid.invalid"] != 2 {
		t.Errorf("alterations: got %v", got)
	}
	plan, err = conform.Compile(schema, profile(rowmodel.LogicalUUID, conform.UUID{}), profile(rowmodel.LogicalUUID, conform.UUID{}))
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Error("a UUID source must plan nothing")
	}
}

func TestTimeOfDayRangeAndLandingAsText(t *testing.T) {
	mem := checked(t)

	values := []any{time.Duration(0), 13*time.Hour + 30*time.Minute + 1500*time.Millisecond, 24 * time.Hour, -time.Second, 25 * time.Hour, nil}
	schema, rec := record(t, mem, column{nullable("at", rowmodel.LogicalTime), values})
	for _, tc := range []struct {
		bound  conform.Time
		valid  []bool
		nulled int64
	}{
		{conform.Day, []bool{true, true, false, false, false, false}, 3},
		{conform.DayThroughMidnight, []bool{true, true, true, false, false, false}, 2},
	} {
		plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalTime, tc.bound))
		if err != nil {
			t.Fatal(err)
		}
		out, got := apply(t, mem, plan, rec)
		for i, valid := range tc.valid {
			if out.Column(0).IsValid(i) != valid {
				t.Errorf("%v at[%d]: valid=%v, want %v", tc.bound, i, out.Column(0).IsValid(i), valid)
			}
		}
		if got["at/time.range"] != tc.nulled {
			t.Errorf("%v alterations: got %v, want %d", tc.bound, got, tc.nulled)
		}
	}

	// A destination with no time type takes the time as its text.
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalTime, conform.Day, conform.LandsAs{Logical: rowmodel.LogicalString}))
	if err != nil {
		t.Fatal(err)
	}
	if got := plan.Schema().Fields[0].Logical; got != rowmodel.LogicalString {
		t.Fatalf("lands as %q, want string", got)
	}
	out, got := apply(t, mem, plan, rec)
	equal(t, text(out.Column(0)), []string{"00:00:00", "13:30:01.5", "", "", "", ""})
	if got["at/time.range"] != 3 || len(got) != 1 {
		t.Errorf("alterations: got %v, want only the range nulls", got)
	}
}

func TestBinaryOverTheLimitLandsAsNull(t *testing.T) {
	mem := checked(t)

	schema, rec := record(t, mem, column{nullable("blob", rowmodel.LogicalBytes), []any{[]byte("ab"), []byte("abcde"), []byte{}, nil}})
	plan, err := conform.Compile(schema, conform.Profile{}, profile(rowmodel.LogicalBytes, conform.Binary{MaxBytes: 4}))
	if err != nil {
		t.Fatal(err)
	}
	out, got := apply(t, mem, plan, rec)
	for i, valid := range []bool{true, false, true, false} {
		if out.Column(0).IsValid(i) != valid {
			t.Errorf("blob[%d]: valid=%v, want %v", i, out.Column(0).IsValid(i), valid)
		}
	}
	if got["blob/binary.length"] != 1 {
		t.Errorf("alterations: got %v", got)
	}
}
