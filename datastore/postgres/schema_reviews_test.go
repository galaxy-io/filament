package postgres_test

import (
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/internal/reviewtest"
)

func TestPostgresSchemaReview(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	if _, err := s.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: pipelineOne, TenantId: tenantA, Name: "test"}); err != nil {
		t.Fatal(err)
	}
	v, err := s.CreatePipelineVersion(ctx, tenantA, pipelineOne, &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{Edges: []*ingestionv1.PipelineEdge{{HourlySchemaCheck: true}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(ctx, filament.RunState{Tenant: tenantA, Run: runOne, Status: filament.RunCompleted, Request: filament.RunRequest{Tenant: tenantA, PipelineID: pipelineOne, PipelineVersionID: v.Id, CheckpointRoute: "route/a/b", SourceConnectionID: connectionOne, SinkConnectionID: connectionTwo}}); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []uint64{1, 2} {
		opened, err := s.ObserveSchema(ctx, tenantA, runOne, seq, filament.SchemaRevision{Resource: "orders", Outcome: "pending approval"})
		if err != nil || opened != (seq == 1) {
			t.Fatalf("opening review: %v %v", opened, err)
		}
	}
	rows, err := s.PipelineSchemaReviews(ctx, tenantA, pipelineOne, true)
	if err != nil || len(rows) != 1 || rows[0].SourceID != connectionOne {
		t.Fatalf("review: %v %v", rows, err)
	}

	targets, err := s.HourlySchemaChecks(ctx)
	if err != nil || len(targets) != 1 || targets[0].VersionID != v.Id {
		t.Fatalf("targets %v %v", targets, err)
	}
	check := filament.SchemaCheck{PipelineID: pipelineOne, VersionID: v.Id, Review: filament.SchemaReview{Route: "route/a/b", SourceID: connectionOne, SinkID: connectionTwo, CheckID: "6287ac2b-dd04-44d3-b886-412f44242d7a", Revision: filament.SchemaRevision{Resource: "orders", Outcome: "pending approval"}}}
	if opened, err := s.ObserveSchemaCheck(ctx, tenantA, 5, check); err != nil || opened {
		t.Fatalf("duplicate check %v %v", opened, err)
	}
	check.VersionID = "eb9e5b5a-6464-454c-a506-4793b88ad755"
	check.Review.Revision.Outcome = "checked"
	if _, err := s.ObserveSchemaCheck(ctx, tenantA, 6, check); err != nil {
		t.Fatal(err)
	}
	saved, err := s.PipelineSchemaReviews(ctx, tenantA, pipelineOne, true)
	if err != nil || len(saved) != 1 || saved[0].CheckID != check.Review.CheckID || saved[0].RunID != "" {
		t.Fatalf("stale check replaced current state %v %v", saved, err)
	}
	check.VersionID = v.Id
	reviewtest.Lifecycle(t, s, tenantA, check, "")
}
