package server

import (
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

// TestRunInfoNamesFailedResources covers the field the UI reads to label a
// completed run that isolated resource failures.
func TestRunInfoNamesFailedResources(t *testing.T) {
	info := runInfoToProto(filament.RunState{
		Status: filament.RunCompleted,
		Resources: []filament.ResourceState{
			{Resource: "orders", Status: filament.RunCompleted},
			{Resource: "customers", Status: filament.RunFailed, Error: "permission denied"},
		},
	})
	if info.GetStatus() != ingestionv1.RunStatus_RUN_STATUS_COMPLETED {
		t.Fatalf("status = %v, want completed", info.GetStatus())
	}
	if got := info.GetFailedResources(); !slices.Equal(got, []string{"customers"}) {
		t.Fatalf("failed resources = %v, want [customers]", got)
	}
}
