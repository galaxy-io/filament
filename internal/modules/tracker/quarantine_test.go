package tracker

import (
	"context"
	"encoding/json"
	"slices"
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

func TestQuarantineSurvivesResumeAndStalePauseDelivery(t *testing.T) {
	m, ds, _ := isolationRun(t)
	ctx := context.Background()
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	prior := []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 2}}
	pause := events.RunPausedEvent{Committed: true, Quarantined: prior, QuarantineDelta: prior}
	deliver(t, m, 1, events.RunPaused, env, pause)
	deliver(t, m, 2, events.RunResumeCommanded, env, events.RunResumeCommandedEvent{})
	deliver(t, m, 3, events.RunStarted, env, events.RunStartedEvent{})
	deliver(t, m, 1, events.RunPaused, env, pause)
	state, err := ds.LoadRun(ctx, env.Tenant, env.Run)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != filament.RunRunning || !slices.Equal(state.Quarantined, prior) {
		t.Fatalf("old pause changed resumed state: status=%d quarantined=%v", state.Status, state.Quarantined)
	}

	totals := []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 3}}
	deliver(t, m, 4, events.RunPaused, env, events.RunPausedEvent{
		Committed: true, Quarantined: totals,
		QuarantineDelta: []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 1}},
	})
	deliver(t, m, 5, events.RunResumeCommanded, env, events.RunResumeCommandedEvent{})
	deliver(t, m, 6, events.RunStarted, env, events.RunStartedEvent{})
	deliver(t, m, 7, events.RunCompleted, env, events.RunCompletedEvent{Quarantined: totals})
	deliver(t, m, 4, events.RunPaused, env, pause)
	state, err = ds.LoadRun(ctx, env.Tenant, env.Run)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != filament.RunCompleted || !slices.Equal(state.Quarantined, totals) || !strings.Contains(state.Error, "3 rows quarantined") {
		t.Fatalf("unexpected completed state: %+v", state)
	}
}

func TestQuarantineWarningPreservesResourceFailure(t *testing.T) {
	m, ds, _ := isolationRun(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	resource := env
	resource.Resource = "users"
	deliver(t, m, 1, events.ResourceFailed, resource, events.ResourceFailedEvent{Error: "read failed"})
	deliver(t, m, 2, events.RunCompleted, env, events.RunCompletedEvent{
		FailedResources: []string{"users"},
		Quarantined:     []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 1}},
	})
	state, err := ds.LoadRun(context.Background(), env.Tenant, env.Run)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Resources) != 1 || state.Resources[0].Status != filament.RunFailed || state.Resources[0].Error != "read failed" {
		t.Fatalf("quarantine overwrote resource failure: %+v", state.Resources)
	}
}

func TestQuarantineWarningPreservesSchemaReview(t *testing.T) {
	prior := []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 2}}
	for _, tc := range []struct {
		name string
		done events.RunCompletedEvent
		want filament.RunStatus
	}{
		{"pending, totals retained", events.RunCompletedEvent{PendingResources: []string{"users"}}, filament.ResourceAwaitingReview},
		{"pending, totals reported", events.RunCompletedEvent{PendingResources: []string{"users"}, Quarantined: prior}, filament.ResourceAwaitingReview},
		{"rejected, totals retained", events.RunCompletedEvent{RejectedResources: []string{"users"}}, filament.ResourceSchemaRejected},
		{"rejected, totals reported", events.RunCompletedEvent{RejectedResources: []string{"users"}, Quarantined: prior}, filament.ResourceSchemaRejected},
		{"completed", events.RunCompletedEvent{Quarantined: prior}, filament.RunCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ds, _ := isolationRun(t)
			env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
			deliver(t, m, 1, events.RunPaused, env, events.RunPausedEvent{Committed: true, Quarantined: prior})
			deliver(t, m, 2, events.RunResumeCommanded, env, events.RunResumeCommandedEvent{})
			deliver(t, m, 3, events.RunStarted, env, events.RunStartedEvent{})
			deliver(t, m, 4, events.RunCompleted, env, tc.done)
			state, err := ds.LoadRun(t.Context(), env.Tenant, env.Run)
			if err != nil {
				t.Fatal(err)
			}
			if state.Status != filament.RunCompleted || !slices.Equal(state.Quarantined, prior) {
				t.Fatalf("unexpected run state: %+v", state)
			}
			if len(state.Resources) != 1 || state.Resources[0].Status != tc.want || !strings.Contains(state.Resources[0].Error, "2 rows quarantined") {
				t.Fatalf("resources = %+v, want status %d with a quarantine warning", state.Resources, tc.want)
			}
		})
	}
}

func TestPartialQuarantinePersistsThroughResume(t *testing.T) {
	m, ds, _ := isolationRun(t)
	ctx := context.Background()
	env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
	totals := []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 2}}
	partial := events.RunPartialEvent{Error: "read failed", Quarantined: totals, QuarantineDelta: totals}
	deliver(t, m, 1, events.RunPartial, env, partial)
	state, err := ds.LoadRun(ctx, env.Tenant, env.Run)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != filament.RunPartial || state.Error != "read failed" || !slices.Equal(state.Quarantined, totals) {
		t.Fatalf("partial state = %+v", state)
	}
	deliver(t, m, 2, events.RunResumeCommanded, env, events.RunResumeCommandedEvent{})
	deliver(t, m, 3, events.RunStarted, env, events.RunStartedEvent{})
	deliver(t, m, 1, events.RunPartial, env, partial)
	state, err = ds.LoadRun(ctx, env.Tenant, env.Run)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != filament.RunRunning || !slices.Equal(state.Quarantined, totals) {
		t.Fatalf("resume lost quarantine: %+v", state)
	}
}

func TestQuarantineClearsOnlyOnAuthoritativeEmptySummary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total []events.RowQuarantineSummary
		want  int
	}{
		{name: "unavailable", want: 1},
		{name: "empty", total: []events.RowQuarantineSummary{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, ds, _ := isolationRun(t)
			env := events.Envelope{Tenant: "t1", Run: "r1", At: time.Now()}
			prior := []events.RowQuarantineSummary{{Resource: "users", Reason: "invalid_decimal", Records: 2}}
			deliver(t, m, 1, events.RunPaused, env, events.RunPausedEvent{Committed: true, Quarantined: prior})
			deliver(t, m, 2, events.RunResumeCommanded, env, events.RunResumeCommandedEvent{})
			deliver(t, m, 3, events.RunStarted, env, events.RunStartedEvent{})
			wire, err := json.Marshal(events.RunCompletedEvent{Quarantined: tc.total})
			if err != nil {
				t.Fatal(err)
			}
			var completed events.RunCompletedEvent
			if err := json.Unmarshal(wire, &completed); err != nil {
				t.Fatal(err)
			}
			deliver(t, m, 4, events.RunCompleted, env, completed)
			state, err := ds.LoadRun(t.Context(), env.Tenant, env.Run)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Quarantined) != tc.want || (tc.want == 0 && state.Error != "") {
				t.Fatalf("unexpected quarantine state: %+v", state)
			}
		})
	}
}
