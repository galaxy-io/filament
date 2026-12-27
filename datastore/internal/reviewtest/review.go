// Package reviewtest exercises the same transactional lifecycle against both stores.
package reviewtest

import (
	"context"
	"errors"
	"testing"

	"github.com/galaxy-io/filament"
	v1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/resolution"
	"github.com/galaxy-io/filament/schema"
)

// Store is the projection and version boundary exercised by the tests.
type Store interface {
	filament.SchemaCheckStore
	filament.SchemaReviewStore
	filament.SchemaProposalStore
	CreatePipelineVersion(context.Context, filament.TenantID, string, *v1.PipelineVersion) (*v1.PipelineVersion, error)
}

// Lifecycle starts with an open observation and reuses the caller's isolated pipeline.
func Lifecycle(t *testing.T, s Store, tenant filament.TenantID, c filament.SchemaCheck, actor string) {
	t.Helper()
	ctx := t.Context()
	edge := &v1.PipelineEdge{FromNode: "from", ToNode: "to", Resource: "products", ReviewSchema: true}
	graph := &v1.PipelineGraph{Nodes: []*v1.PipelineNode{{Id: "from", ConnectionId: c.Review.SourceID}, {Id: "to", ConnectionId: c.Review.SinkID}}, Edges: []*v1.PipelineEdge{edge}}
	c.Review.Route = "route/from/to"
	c.Review.Revision = filament.SchemaRevision{Resource: "products", Destination: "products", Policy: "safe_widen", Outcome: "pending approval", Proposals: []schema.Proposal{{Kind: "type", Column: "cost", Token: "first", Allowed: true}}}
	for i, token := range []string{"first", "next"} {
		c.Review.Revision.Proposals[0].Token = token
		opened, err := s.ObserveSchemaCheck(ctx, tenant, uint64(i+10), c)
		if err != nil || !opened {
			t.Fatalf("open %s %v %v", token, opened, err)
		}
	}
	save := func() error {
		_, err := s.CreatePipelineVersion(resolution.WithBase(ctx, c.VersionID), tenant, c.PipelineID, &v1.PipelineVersion{Graph: graph, CreatedByUserId: actor})
		return err
	}
	edge.ApprovedChanges = map[string]string{"cost": "first"}
	if err := save(); !errors.Is(err, resolution.ErrStale) {
		t.Fatalf("stale token %v", err)
	}
	edge.ApprovedChanges["cost"] = "next"
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- save() }()
	}
	one, two := <-results, <-results
	if one != nil {
		one, two = two, one
	}
	if one != nil || !errors.Is(two, resolution.ErrStale) {
		t.Fatalf("concurrent saves %v %v", one, two)
	}
	if opened, err := s.ObserveSchemaCheck(ctx, tenant, 15, c); err != nil || opened {
		t.Fatalf("late check %v %v", opened, err)
	}
	history, err := s.SchemaTransitions(ctx, tenant, c.PipelineID)
	if err != nil {
		t.Fatal(err)
	}
	var states []filament.SchemaTransition
	for _, p := range history {
		if p.Resource == "products" {
			states = append(states, p)
		}
	}
	if len(states) != 4 || states[0].State != "approved" || states[0].Actor != actor || states[0].Version != 2 || states[3].State != "pending" {
		t.Fatalf("history %+v", states)
	}
	for _, p := range states[1:3] {
		if p.Token == "first" && (p.State != "superseded" || p.ID != states[3].ID) {
			t.Fatalf("superseded %+v", p)
		}
		if p.Token == "next" && (p.State != "pending" || p.ID != states[0].ID) {
			t.Fatalf("new %+v", p)
		}
	}
}
