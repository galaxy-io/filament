package export

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// An export tracker must carry the cursor field's declared epoch unit,
// like the extraction tracker does. With unit: milliseconds and a bare
// epoch seed the tracker has to normalize the seed instead of failing
// setup with "is not a timestamp".
func TestExportTrackerCopiesDeclaredCursorEpochUnit(t *testing.T) {
	tests := []struct {
		name string
		unit string
		seed string
		want string
	}{
		{name: "milliseconds", unit: "milliseconds", seed: "946684800000", want: "2000-01-01T00:00:00Z"},
		{name: "seconds", unit: "seconds", seed: "946684800", want: "2000-01-01T00:00:00Z"},
		{name: "unset unit with ISO seed still works", unit: "", seed: "2000-01-01T00:00:00Z", want: "2000-01-01T00:00:00Z"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := manifest.Resource{
				Name: "items",
				Fields: []manifest.FieldSpec{
					{Name: "updated_at", Path: "updated_at", Type: "timestamptz", Unit: tc.unit},
				},
				Incremental: &manifest.IncrementalSpec{
					CursorField: "updated_at",
					Comparator:  "time",
					StartParam:  "since",
					InjectInto:  "query",
				},
			}
			tracker, err := exportTracker(res, true, tc.seed, 0)
			if err != nil {
				t.Fatalf("exportTracker(seed %q) error = %v", tc.seed, err)
			}
			if tracker == nil {
				t.Fatal("exportTracker returned a nil tracker")
			}
			if got := tracker.Current(); got != tc.want {
				t.Errorf("tracker.Current() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Without a declared unit a bare epoch seed is still not a timestamp,
// as before; only a declared unit makes the number readable.
func TestExportTrackerRejectsBareEpochWithoutDeclaredUnit(t *testing.T) {
	res := manifest.Resource{
		Name: "items",
		Fields: []manifest.FieldSpec{
			{Name: "updated_at", Path: "updated_at", Type: "timestamptz"},
		},
		Incremental: &manifest.IncrementalSpec{
			CursorField: "updated_at",
			Comparator:  "time",
			StartParam:  "since",
			InjectInto:  "query",
		},
	}
	_, err := exportTracker(res, true, "946684800000", 0)
	if err == nil {
		t.Fatal("exportTracker accepted a bare epoch seed with no declared unit")
	}
	if !strings.Contains(err.Error(), "is not a timestamp") {
		t.Fatalf("exportTracker error = %v, want it to mention the timestamp parse", err)
	}
}
