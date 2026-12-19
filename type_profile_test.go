package filament_test

import (
	"reflect"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
)

type configuredProfile struct{ profile conform.Profile }

func (c configuredProfile) TypeProfile() conform.Profile { return c.profile }

func TestTypeProfileOf(t *testing.T) {
	declared := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalString: nil,
	}}
	configured := conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{
		rowmodel.LogicalBytes: nil,
	}}
	for _, tc := range []struct {
		name      string
		connector any
		want      conform.Profile
	}{
		{"static", struct{}{}, declared},
		{"configured", configuredProfile{configured}, configured},
		{"empty override", configuredProfile{}, conform.Profile{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := filament.TypeProfileOf(tc.connector, declared)
			if !reflect.DeepEqual(got, tc.want) || got.Declared() != (len(tc.want.Types) > 0) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
