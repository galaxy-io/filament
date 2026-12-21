package server

import (
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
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
