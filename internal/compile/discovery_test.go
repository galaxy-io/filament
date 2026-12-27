package compile

import (
	"errors"
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/resolution"
)

func TestMatchTables(t *testing.T) {
	e := &ingestionv1.PipelineEdge{FromNode: "source", ToNode: "sink", Resource: "orders_us", IncludePattern: "orders_*", DestinationResource: "approved", WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND}
	catalog := map[string][]filament.Resource{"source": {{Name: "orders_us", Selectable: true}, {Name: "orders_uk", Selectable: true}, {Name: "orders_ca", Selectable: true}, {Name: "orders_disabled"}, {Name: "other", Selectable: true}}}
	edges := []*ingestionv1.PipelineEdge{e}
	got, err := matchTables(edges, catalog, map[string][]string{})
	if err != nil || len(got) != 3 || got[1].Resource != "orders_ca" || got[2].Resource != "orders_uk" || got[2].WriteMode != e.WriteMode || got[2].DestinationResource != "" || got[2].IncludePattern != "" {
		t.Fatalf("expanded %v, err %v", got, err)
	}
	e.ReviewMatches = true
	pending := map[string][]string{}
	if matches, err := matchTables(edges, catalog, pending); err != nil || len(matches) != 1 || len(pending[routeKey("source", "sink")]) != 2 {
		t.Fatalf("review enrolled tables %v, %v, %v", matches, pending, err)
	}
	e.ReviewMatches = false
	e.DestinationResource = "orders_uk"
	if _, err := matchTables(edges, catalog, map[string][]string{}); !errors.Is(err, ErrInvalid) {
		t.Fatal("destination collision accepted")
	}
	for _, p := range []string{"orders", "**", " *"} {
		e.IncludePattern = p
		if !errors.Is(ValidatePatterns(edges), ErrInvalid) {
			t.Fatalf("invalid pattern %q", p)
		}
	}
}

func TestPatternAdmission(t *testing.T) {
	e := &ingestionv1.PipelineEdge{Resource: "orders_us", IncludePattern: "orders_*", ReadMode: ingestionv1.ReadMode_READ_MODE_INCREMENTAL}
	if !errors.Is(ValidatePatternSource(e, "sqlserver"), ErrInvalid) || !errors.Is(ValidatePatterns([]*ingestionv1.PipelineEdge{e}), ErrInvalid) {
		t.Fatal("accepted an unsupported source or automatic incremental match")
	}
	e.ReviewMatches = true
	if err := ValidatePatterns([]*ingestionv1.PipelineEdge{e}); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePatternSource(e, "postgres"); err != nil {
		t.Fatal(err)
	}
}

func TestMissingDiscoveryClosesOnlyTheMatchingRoute(t *testing.T) {
	edge := &ingestionv1.PipelineEdge{FromNode: "a", ToNode: "b", Resource: "orders", IncludePattern: "orders_*", ReviewMatches: true}
	graph := resolution.Index(&ingestionv1.PipelineGraph{Edges: []*ingestionv1.PipelineEdge{edge}})
	pending := filament.SchemaReview{Route: "route/a/b", Revision: filament.SchemaRevision{Resource: "orders_eu", Destination: "orders_eu", Policy: "review", Outcome: "pending approval"}}
	other := pending
	other.SourceID = "other"
	rows := closeMissingMatches(graph, pending.Route, nil, []filament.SchemaReview{other, pending})
	if len(rows) != 1 || rows[0].Outcome != "missing" {
		t.Fatal(rows)
	}
	var entry resolution.Entry
	entry.Observe(pending.Revision, 1, resolution.Origin{})
	entry.Observe(rows[0], 2, resolution.Origin{})
	if entry.Pending() || entry.Fingerprint != "" || entry.Events[len(entry.Events)-1].State != resolution.Superseded {
		t.Fatal(entry)
	}
	if opened, _ := entry.Observe(pending.Revision, 3, resolution.Origin{}); !opened {
		t.Fatal("returning table must reopen")
	}
}
