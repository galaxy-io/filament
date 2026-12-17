package parquet

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/rowmodel"
)

// Parquet holds every value, so no source reaches outside it and a batch
// bound for a Parquet file is never rewritten.
func TestTypeProfileAltersNothing(t *testing.T) {
	profile := TypeProfile()
	conformtest.Declares(t, profile)
	plan, err := conform.Compile(rowmodel.Schema{Resource: "t", Fields: conformtest.Fields()}, conform.Profile{}, profile)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Errorf("the plan rewrites a batch: lands as %+v", plan.Schema().Fields)
	}
}
