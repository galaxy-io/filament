package tracker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
)

func TestCompletedRunReportsQuarantinedRows(t *testing.T) {
	m, ds, _ := isolationRun(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	deliver(t, m, 1, events.RunCompleted, env, events.RunCompletedEvent{
		Records: 5,
		Quarantined: []events.RowQuarantineSummary{
			{Resource: "users", Reason: "invalid_decimal", Records: 1},
			{Resource: "users", Reason: "invalid_uuid", Records: 1},
		},
	})
	state, err := ds.LoadRun(context.Background(), "t1", "r1")
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != filament.RunCompleted || state.Records != 5 || !strings.Contains(state.Error, "2 rows quarantined in _filament_quarantine") {
		t.Fatalf("unexpected run state: %+v", state)
	}
	if len(state.Resources) != 1 || state.Resources[0].Status != filament.RunCompleted || !strings.Contains(state.Resources[0].Error, "invalid_decimal") || !strings.Contains(state.Resources[0].Error, "invalid_uuid") {
		t.Fatalf("unexpected resource warnings: %+v", state.Resources)
	}
}
