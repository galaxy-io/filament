package source

import (
	"testing"

	"github.com/galaxy-io/filament"
)

func TestPlanReplicationStreamWithoutURI(t *testing.T) {
	s := &Source{}
	plan, err := s.PlanReplicationStream(filament.ReplicationStreamPlanningRequest{
		Execution:           filament.ExecutionContinuous,
		SourceConnectionID:  "conn",
		ReplicationStreamID: "rs",
		Config:              filament.NewConfig(map[string]any{"streams": []any{"orders"}}),
		Resources:           []string{"orders"},
	})
	if err != nil {
		t.Fatalf("plan without uri: %v", err)
	}
	if len(plan.Resources) != 1 || plan.Resources[0] != "orders" {
		t.Fatalf("resources = %v, want [orders]", plan.Resources)
	}
}

func TestPlanReplicationStreamConsumerNameIsPerStream(t *testing.T) {
	s := &Source{}
	plan := func(id string) (filament.ReplicationStreamPlan, error) {
		return s.PlanReplicationStream(filament.ReplicationStreamPlanningRequest{
			Execution:           filament.ExecutionContinuous,
			SourceConnectionID:  "conn",
			ReplicationStreamID: id,
			Config:              filament.NewConfig(map[string]any{"streams": []any{"orders"}}),
			Resources:           []string{"orders"},
		})
	}
	a, err := plan("rs-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := plan("rs-b")
	if err != nil {
		t.Fatal(err)
	}
	if a.ConsumerName != "filament-rs-a" {
		t.Fatalf("consumer name = %q, want filament-rs-a", a.ConsumerName)
	}
	if a.ConsumerName == b.ConsumerName {
		t.Fatalf("two streams share consumer name %q", a.ConsumerName)
	}
	if _, err := plan(""); err == nil {
		t.Fatal("empty replication stream ID should be rejected")
	}
}
