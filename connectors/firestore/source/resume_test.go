package firestore

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

func TestPlanResumeFreshPlanReadsFromStart(t *testing.T) {
	plans, err := New().PlanResume(context.Background(), []string{"users", "orders"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"users", "orders"} {
		after, err := resumeAfter(plans[r])
		if err != nil || after != "" {
			t.Fatalf("%s: resumeAfter = %q, %v; want start", r, after, err)
		}
		if plans[r].Resource() != r {
			t.Fatalf("%s: plan resource = %q", r, plans[r].Resource())
		}
	}
}

func TestPlanResumeKeepsPreviousProgress(t *testing.T) {
	ctx := context.Background()
	src := New()
	plans, err := src.PlanResume(ctx, []string{"users"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The pipeline merges each batch's last RowMeta.Key into the plan.
	progressed := checkpoint.MergeShardDelta(plans["users"], checkpoint.NewShardDelta("users", 0, []string{"u42"}))

	// A durable checkpoint is JSON round-tripped between runs.
	raw, err := json.Marshal(progressed)
	if err != nil {
		t.Fatal(err)
	}
	var stored filament.CheckpointData
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}

	resumed, err := src.PlanResume(ctx, []string{"users"}, map[string]filament.Checkpoint{"users": &stored})
	if err != nil {
		t.Fatal(err)
	}
	after, err := resumeAfter(resumed["users"])
	if err != nil || after != "u42" {
		t.Fatalf("resumeAfter = %q, %v; want u42", after, err)
	}
}

func TestPlanResumeReplacesForeignLayout(t *testing.T) {
	foreign := checkpoint.KeysetCheckpoint{
		Mode:   checkpoint.ModeKeyset,
		Cols:   []string{"id"},
		Shards: []checkpoint.KeysetShard{{Key: []string{"7"}}},
	}.ToCheckpoint("users")
	plans, err := New().PlanResume(context.Background(), []string{"users"}, map[string]filament.Checkpoint{"users": foreign})
	if err != nil {
		t.Fatal(err)
	}
	if after, err := resumeAfter(plans["users"]); err != nil || after != "" {
		t.Fatalf("resumeAfter = %q, %v; want a fresh plan", after, err)
	}
}

func TestResumeAfterRejectsUnknownPlan(t *testing.T) {
	foreign := checkpoint.KeysetCheckpoint{
		Mode:   checkpoint.ModeKeyset,
		Cols:   []string{colDocumentID},
		Shards: []checkpoint.KeysetShard{{}, {}},
	}.ToCheckpoint("users")
	if _, err := resumeAfter(foreign); err == nil {
		t.Fatal("want an error for a two-shard plan")
	}
	if after, err := resumeAfter(nil); err != nil || after != "" {
		t.Fatalf("nil plan = %q, %v; want start", after, err)
	}
}
