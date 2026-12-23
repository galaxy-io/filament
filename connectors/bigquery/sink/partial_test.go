package bigquery

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sqlfold/sqlfoldtest"
)

func TestPartialPublication(t *testing.T) {
	s, f := newFixture(t, filament.IngestionCDCMerge, "events")
	applyBatch(t, s, "events", 1)
	b := sqlfoldtest.Patch(t, s.tables["events"].model)
	b.Resource = "events"
	if _, err := s.Apply(t.Context(), b, filament.ApplyOptions{Policy: s.policies["events"]}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.masks) != 2 || f.masks[0] != "" || f.masks[1] != "01" {
		t.Fatalf("staged masks %q", f.masks)
	}
	if len(f.statements) != 1 {
		t.Fatalf("publication count %d", len(f.statements))
	}
	for _, want := range []string{"BEGIN TRANSACTION", "FIRST_VALUE(s.`value`)", "SUBSTR(", "ERROR(", "MERGE INTO", "COMMIT TRANSACTION"} {
		if !strings.Contains(f.statements[0], want) {
			t.Fatalf("missing %q in %s", want, f.statements[0])
		}
	}
}
