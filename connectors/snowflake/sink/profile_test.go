package snowflake

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
	"github.com/galaxy-io/filament/rowmodel"
)

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		return columnType(f)
	})
}

func TestDescribeColumn(t *testing.T) {
	var d conform.Destination
	for _, typ := range []string{"VARCHAR(20000000)", "NUMBER(12, 3)", "TIMESTAMP_TZ(3)", "BINARY(9000000)"} {
		if err := describeColumn(&d, dbprofile.Column{Name: typ}, typ); err != nil {
			t.Fatal(err)
		}
	}
	if d.Fields[0].Length != 20000000 || d.Fields[1].Precision != 12 || d.Fields[1].Scale != 3 || d.Fields[2].Resolution != 1000 || d.Fields[3].Length != 9000000 {
		t.Fatal(d.Fields)
	}
}
