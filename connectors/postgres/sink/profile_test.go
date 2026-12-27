package postgres

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
)

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		return columnType(f, false)
	})
}

func TestTemporalColumnTypes(t *testing.T) {
	for tick, want := range map[int]string{125: "timestamp(6)", 200: "timestamp(6)", 500: "timestamp(6)", 1000: "timestamp(3)"} {
		if got := columnType(rowmodel.Field{Logical: rowmodel.LogicalTimestamp, Resolution: tick}, false); got != want {
			t.Errorf("tick %d: got %s, want %s", tick, got, want)
		}
	}
	for typ, want := range map[string]string{
		"time(2) without time zone":      "time(2)",
		"timestamp(3) without time zone": "timestamp(3)",
		"timestamp(4) with time zone":    "timestamptz(4)",
	} {
		for _, suffix := range []string{"", "[]"} {
			if got := normalizeType(typ + suffix); got != want+suffix {
				t.Errorf("%s: got %s, want %s", typ+suffix, got, want+suffix)
			}
		}
	}
}

func TestJSONStorage(t *testing.T) {
	f := rowmodel.Field{Name: "doc", Native: "json", Logical: rowmodel.LogicalJSON, Nullable: true}
	model := rowmodel.Schema{Fields: []rowmodel.Field{f}}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
	defer b.Release()
	b.Field(0).(*array.StringBuilder).AppendValues([]string{`"\u0000"`, `1e1000000`, `"\ud800"`, `{`}, nil)
	rec := b.NewRecordBatch()
	defer rec.Release()
	for _, tc := range []struct {
		source, live string
		nulls        int
	}{{engine, "", 1}, {"mysql", "", 4}, {"mysql", "json", 1}, {engine, "jsonb", 4}} {
		model.Engine = tc.source
		var live rowmodel.Schema
		if tc.live != "" {
			live = model.Clone()
			live.Fields[0].Native = tc.live
		}
		plan, err := conform.Compile(model, conform.Profile{}, typeProfile, conform.WithDestination(live))
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := plan.Apply(nil, rec)
		if err != nil {
			t.Fatal(err)
		}
		defer out.Release()
		if out.Column(0).NullN() != tc.nulls || !out.Column(0).IsNull(3) {
			t.Fatal(tc, out)
		}
	}
}

func TestNumericArraySpecials(t *testing.T) {
	f := rowmodel.Field{Name: "nums", Logical: rowmodel.LogicalArray, Native: "numeric(10,2)[]", Precision: 10, Scale: 2}
	model := rowmodel.Schema{Fields: []rowmodel.Field{f}}
	live := conform.Destination{Schema: model}
	live.Add(f.Name, arrayBound(f, nil))
	plan, err := conform.Compile(model, conform.Profile{}, typeProfile, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
	defer b.Release()
	b.Field(0).(*array.StringBuilder).Append("{NaN,1.239,NULL}")
	rec := b.NewRecordBatch()
	defer rec.Release()
	out, changes, err := plan.Apply(nil, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if out.Column(0).ValueStr(0) != "{NaN,1.24,NULL}" || len(changes) != 1 || changes[0].Rule != conform.RuleDecimalScale {
		t.Fatal(out, changes)
	}
}

func TestNumericInfinity(t *testing.T) {
	model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "bounded", Logical: rowmodel.LogicalDecimal, Precision: 50, Scale: 2, DecimalAsText: true, Nullable: true},
		{Name: "free", Logical: rowmodel.LogicalDecimal, DecimalAsText: true, Nullable: true},
	}}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
	defer b.Release()
	for i := range model.Fields {
		b.Field(i).(*array.StringBuilder).AppendValues([]string{"Infinity", "-Infinity", "123.45"}, nil)
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	for _, options := range [][]conform.Option{nil, {conform.WithDestination(model)}} {
		plan, err := conform.Compile(model, conform.Profile{}, profileFor(140000), options...)
		if err != nil {
			t.Fatal(err)
		}
		fields := plan.Schema().Fields
		if columnType(fields[0], false) != "numeric(50,2)" || columnType(fields[1], false) != "numeric" {
			t.Fatal(fields)
		}
		out, counts, err := plan.Apply(nil, rec)
		if err != nil {
			t.Fatal(err)
		}
		defer out.Release()
		if len(counts) != 1 || counts[0].Column != "bounded" || counts[0].Rule != conform.RuleDecimalInfinity || counts[0].Values != 2 {
			t.Fatal(counts)
		}
		if out.Column(0).NullN() != 2 || out.Column(0).ValueStr(2) != "123.45" || !array.Equal(out.Column(1), rec.Column(1)) {
			t.Fatal(out)
		}
	}
}

// numeric gained its infinities in Postgres 14. An older server lands one as
// null, and a sink that is not open yet answers with the spec's profile.
func TestTypeProfileFollowsTheServerVersion(t *testing.T) {
	for version, want := range map[int]bool{0: true, 130012: false, 140000: true, 170002: true} {
		decimal := profileFor(version).Types[rowmodel.LogicalDecimal][0].(conform.Decimal)
		if decimal.Infinity != want || !decimal.NaN {
			t.Errorf("version %d: infinity=%v nan=%v", version, decimal.Infinity, decimal.NaN)
		}
	}
}
