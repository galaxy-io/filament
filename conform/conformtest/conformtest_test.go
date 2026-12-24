package conformtest

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestCheckBound(t *testing.T) {
	p := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalTimestamp: {conform.Resolution{Micros: 1000}},
		rowmodel.LogicalFloat32:   {conform.LandsAs{Logical: rowmodel.LogicalFloat64}},
		rowmodel.LogicalFloat64:   {conform.Number{}},
	}}
	for _, logical := range []rowmodel.LogicalType{rowmodel.LogicalTimestamp, rowmodel.LogicalFloat32, rowmodel.LogicalFloat64} {
		if err := checkBound(p, logical); err == nil {
			t.Errorf("%s: accepted a profile without a value constraint", logical)
		}
	}
	p.Types[rowmodel.LogicalFloat64] = []conform.Constraint{conform.Float{}, conform.Number{}}
	if err := checkBound(p, rowmodel.LogicalFloat32); err != nil {
		t.Fatal(err)
	}
}
