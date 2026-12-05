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
