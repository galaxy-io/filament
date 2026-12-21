package server

import (
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/resolution"
	"github.com/galaxy-io/filament/schema"
)

func TestSavedReviewDecisions(t *testing.T) {
	e := &ingestionv1.PipelineEdge{Resource: "orders", IncludePattern: "orders_*", ReviewMatches: true}
	r := filament.SchemaRevision{Resource: "orders_eu", Policy: "review"}
	if !needsReview(e, r) {
		t.Fatal("new table missed")
	}
	e.IgnoredTables = []string{"orders_eu"}
	if needsReview(e, r) {
		t.Fatal("ignored table still pending")
	}
	r = filament.SchemaRevision{Resource: "orders", Destination: "orders", Policy: "safe_widen", Proposals: []schema.Proposal{{Kind: "type", Column: "amount", Token: "change", Allowed: true}, {Kind: "add_field", Column: "region", Token: "add", Allowed: true}}}
	e.KeepLimits = []string{"amount"}
	if !needsReview(e, r) {
		t.Fatal("partial decision treated as complete")
	}
	e.ApprovedChanges = map[string]string{"region": "add"}
	if needsReview(e, r) {
		t.Fatal("fully resolved")
	}
	r.Proposals[1].Token = "new"
	if !needsReview(e, r) {
		t.Fatal("stale approval accepted")
	}
}

func TestHistoryDecisionAfterCleanInspections(t *testing.T) {
	waiting := filament.SchemaRevision{Resource: "items", Destination: "items", Outcome: "pending approval", Policy: "safe_widen", Proposals: []schema.Proposal{{Column: "cost", Kind: "type", Allowed: true, Token: "widen"}}}
	var entry resolution.Entry
	entry.Observe(waiting, 1, resolution.Origin{Run: "waiting"})
	prepared := waiting
	prepared.Outcome = "prepared"
	run := resolution.Origin{Run: "approved"}
	entry.Observe(prepared, 2, run)
	if !entry.Confirm(3, run) {
		t.Fatal("commit not confirmed")
	}
	clean := prepared
	clean.Proposals = nil
	clean.Inspected = true
	clean.Outcome = "checked"
	for seq := int64(4); seq <= 5; seq++ {
		entry.Observe(clean, seq, resolution.Origin{Check: "clean"})
		if got := historyDecision(waiting, entry.SchemaReview); got != resolution.Applied || entry.Pending() {
			t.Fatalf("decision %q", got)
		}
	}
}
