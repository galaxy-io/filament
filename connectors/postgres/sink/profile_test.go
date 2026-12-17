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
