package sqlite

import (
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/internal/reviewtest"
)

func TestSchemaReviewQueue(t *testing.T) {
	ctx := t.Context()
	s := NewMemory()
	defer s.Close()
	_, err := s.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "p", TenantId: "t", Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.CreatePipelineVersion(ctx, "t", "p", &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{Edges: []*ingestionv1.PipelineEdge{{HourlySchemaCheck: true}}}, CreatedByUserId: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.LoadPipelineVersion(ctx, "t", "p", 0)
	if err != nil || v.CreatedByUserId != "alice" {
		t.Fatalf("missing actor %v %v", v, err)
	}
	for _, run := range []filament.RunID{"a", "b"} {
		if err := s.SaveRun(ctx, filament.RunState{Tenant: "t", Run: run, Status: filament.RunCompleted, Request: filament.RunRequest{Tenant: "t", PipelineID: "p", PipelineVersionID: v.Id, CheckpointRoute: "route/s/d", SourceConnectionID: "src", SinkConnectionID: "dst"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		seq     uint64
		run     filament.RunID
		outcome string
		opened  bool
	}{
		{1, "a", "pending approval", true}, {2, "b", "pending approval", false}, {3, "b", "prepared", false}, {1, "a", "pending approval", false}, {4, "b", "pending approval", true},
	} {
		opened, err := s.ObserveSchema(ctx, "t", tc.run, tc.seq, filament.SchemaRevision{Resource: "orders", Outcome: tc.outcome})
		if err != nil || opened != tc.opened {
			t.Fatalf("%+v got %v %v", tc, opened, err)
		}
	}
	for tenant, want := range map[filament.TenantID]int{"t": 1, "other": 0} {
		rows, err := s.PipelineSchemaReviews(ctx, tenant, "p", true)
		if err != nil || len(rows) != want {
			t.Fatalf("reviews %v %v", rows, err)
		}
	}

	targets, err := s.HourlySchemaChecks(ctx)
	if err != nil || len(targets) != 1 || targets[0].VersionID != v.Id {
		t.Fatalf("targets %v %v", targets, err)
	}
	check := filament.SchemaCheck{PipelineID: "p", VersionID: v.Id, Review: filament.SchemaReview{Route: "route/s/d", SourceID: "src", SinkID: "dst", CheckID: "6287ac2b-dd04-44d3-b886-412f44242d7a", Revision: filament.SchemaRevision{Resource: "orders", Outcome: "pending approval"}}}
	if opened, err := s.ObserveSchemaCheck(ctx, "t", 5, check); err != nil || opened {
		t.Fatalf("duplicate check %v %v", opened, err)
	}
	check.VersionID = "eb9e5b5a-6464-454c-a506-4793b88ad755"
	check.Review.Revision.Outcome = "checked"
	if _, err := s.ObserveSchemaCheck(ctx, "t", 6, check); err != nil {
		t.Fatal(err)
	}
	saved, err := s.PipelineSchemaReviews(ctx, "t", "p", true)
	if err != nil || len(saved) != 1 || saved[0].CheckID != check.Review.CheckID || saved[0].RunID != "" {
		t.Fatalf("stale check replaced current state %v %v", saved, err)
	}
	check.VersionID = v.Id
	reviewtest.Lifecycle(t, s, "t", check, "reviewer")
}
