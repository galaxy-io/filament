package redshift

import (
	"testing"

	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
)

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		target, stage := columnTypes(f)
		return target + "/" + stage
	})
}
