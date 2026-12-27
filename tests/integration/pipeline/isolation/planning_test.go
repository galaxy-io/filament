//go:build integration

package isolation_test

import (
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/internal/testutil"
)

// Exercise schema discovery and both checkpoint planners through RunOne.
// The missing table fails discovery. The reader sees d but cannot SELECT it.
func checkPlanning(t *testing.T, sources *registry.Sources, sinks *registry.Sinks, denied string, src, dst filament.Ref, seed func(*testing.T)) {
	t.Helper()
	for _, mode := range []filament.IngestionType{filament.IngestionFullUpsert, filament.IngestionIncrementalUpsert} {
		t.Run(string(mode), func(t *testing.T) {
			seed(t)
			spec := filament.RunSpec{
				Tenant: "t1", Run: "planning", Source: src, Sink: dst,
				PipelineID: "pipe", PipelineVersionID: "v1", CheckpointRoute: "route",
				Resources:      []string{"iso_e2e_a", "iso_e2e_missing", denied, "iso_e2e_c"},
				IngestionTypes: map[string]filament.IngestionType{"": mode},
				Options:        filament.RunOptions{IsolateResourceFailures: true},
			}
			if mode == filament.IngestionIncrementalUpsert {
				spec.CursorConfigs = map[string]filament.ResourceCursorConfig{}
				for _, name := range spec.Resources {
					spec.CursorConfigs[name] = filament.ResourceCursorConfig{Field: "id"}
				}
			}
			fact := testutil.RunToTerminal(t, t.Context(), sources, sinks, spec)
			done, ok := fact.Data.(events.RunCompletedEvent)
			if !ok || done.Records != 1000 || !slices.Equal(done.FailedResources, []string{denied, "iso_e2e_missing"}) {
				t.Fatalf("terminal = %#v", fact.Data)
			}
		})
	}

	// Upsert validates the cursor in the shared write plan. Append reaches
	// the connector's incremental planner directly.
	for _, tc := range []struct {
		name   string
		mode   filament.IngestionType
		cursor filament.ResourceCursorConfig
	}{
		{"dropped cursor upsert", filament.IngestionIncrementalUpsert, filament.ResourceCursorConfig{Field: "removed"}},
		{"dropped cursor append", filament.IngestionIncrementalAppend, filament.ResourceCursorConfig{Field: "removed"}},
		{"integer lookback", filament.IngestionIncrementalAppend, filament.ResourceCursorConfig{Field: "id", LookbackSeconds: 30}},
		{"negative lookback", filament.IngestionIncrementalAppend, filament.ResourceCursorConfig{Field: "id", LookbackSeconds: -1}},
		{"invalid start", filament.IngestionIncrementalAppend, filament.ResourceCursorConfig{Field: "id", Start: "invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seed(t)
			spec := filament.RunSpec{
				Tenant: "t1", Run: "cursor", Source: src, Sink: dst,
				PipelineID: "pipe", PipelineVersionID: "v1", CheckpointRoute: "route",
				Resources:      []string{"iso_e2e_a", "iso_e2e_keyless", "iso_e2e_c"},
				IngestionTypes: map[string]filament.IngestionType{"": tc.mode},
				CursorConfigs:  map[string]filament.ResourceCursorConfig{"iso_e2e_a": tc.cursor, "iso_e2e_keyless": {Field: "id"}, "iso_e2e_c": {Field: "id"}},
				Options:        filament.RunOptions{IsolateResourceFailures: true},
			}
			fact := testutil.RunToTerminal(t, t.Context(), sources, sinks, spec)
			done, ok := fact.Data.(events.RunCompletedEvent)
			if !ok || done.Records != 500 || !slices.Equal(done.FailedResources, []string{"iso_e2e_a", "iso_e2e_keyless"}) {
				t.Fatalf("terminal = %#v", fact.Data)
			}
		})
	}
}
