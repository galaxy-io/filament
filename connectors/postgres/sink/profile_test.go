package postgres

import (
	"testing"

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
