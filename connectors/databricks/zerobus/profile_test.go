package zerobus

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
)

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift. A time is
// the exception: the sink had no column for one.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		typ, err := deltaType(f)
		if err != nil {
			return err.Error()
		}
		return typ
	}, "time")
}

func TestTypeProfileLandsATimeAsText(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "at", Logical: rowmodel.LogicalTime, Nullable: true}}}
	plan, err := conform.Compile(schema, conform.Profile{}, typeProfile)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := deltaType(plan.Schema().Fields[0]); err != nil || got != "STRING" {
		t.Errorf("a time lands as %q (%v), want STRING", got, err)
	}
}
