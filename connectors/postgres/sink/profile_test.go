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
