package tracker

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
)

func TestFailedIntervalFlushKeepsPriorChangesForRetry(t *testing.T) {
	m, ds, now := clocked(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", Resource: "orders"}
	batch := events.BatchWrittenEvent{Records: 10}
	deliver(t, m, 1, events.BatchWritten, env, batch)
	deliver(t, m, 2, events.BatchWritten, env, batch)
	deliver(t, m, 3, events.BatchConformed, env, events.BatchConformedEvent{
		Totals: []filament.ConformedValues{{Column: "amount", Rule: "decimal.scale", Action: "round", Values: 7}},
	})
	*now = now.Add(totalsFlushInterval)
	ds.failSave = true
	msg := fakeMsg{fact: events.NewFact(events.BatchWritten, env, batch), seq: 4}
	if err := m.onFact(t.Context(), msg); err == nil {
		t.Fatal("acknowledged a failed interval flush")
	}
	ds.failSave = false
	if err := m.onFact(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	state, err := ds.LoadRun(t.Context(), env.Tenant, env.Run)
	if err != nil {
		t.Fatal(err)
	}
	if state.Records != 30 || len(state.Resources) != 1 || state.Resources[0].Records != 30 || state.Resources[0].AlteredValues() != 7 {
		t.Fatalf("after retry got %d records and resources %+v", state.Records, state.Resources)
	}
}

func TestConformedBatchesAccumulatePerColumnAndRule(t *testing.T) {
	ctx := context.Background()
	m, ds := mounted(t)
	if err := ds.SaveRun(ctx, filament.RunState{Run: "r1", Tenant: "t1", Status: filament.RunRunning, Request: filament.RunRequest{PipelineID: "pipe"}}); err != nil {
		t.Fatal(err)
	}
	env := func(resource string) events.Envelope {
		return events.Envelope{Tenant: "t1", Run: "r1", Resource: resource, At: time.Now()}
	}
	overflow := events.ConformedColumn{Column: "amount", Rule: "decimal.overflow", Action: "null", Values: 2}
	rounded := events.ConformedColumn{Column: "amount", Rule: "decimal.scale", Action: "round", Values: 5, Repeated: 1}
	deliver(t, m, 1, events.BatchConformed, env("orders"), events.BatchConformedEvent{Alterations: []events.ConformedColumn{overflow, rounded}})
	deliver(t, m, 2, events.BatchWritten, env("orders"), events.BatchWrittenEvent{Records: 10, Bytes: 100})
	deliver(t, m, 3, events.BatchConformed, env("orders"), events.BatchConformedEvent{Alterations: []events.ConformedColumn{overflow}})
	deliver(t, m, 4, events.BatchConformed, env("users"), events.BatchConformedEvent{Alterations: []events.ConformedColumn{{Column: "born", Rule: "temporal.range", Action: "null", Values: 1}}})
	// A redelivered fact must not count twice.
	deliver(t, m, 3, events.BatchConformed, env("orders"), events.BatchConformedEvent{Alterations: []events.ConformedColumn{overflow}})
	deliver(t, m, 5, events.RunCompleted, env(""), events.RunCompletedEvent{Records: 10, Bytes: 100})

	state, err := ds.LoadRun(ctx, "t1", "r1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]filament.ConformedValues{}
	for _, r := range state.Resources {
		got[r.Resource] = r.Conformed
	}
	wantOrders := []filament.ConformedValues{
		{Column: "amount", Rule: "decimal.overflow", Action: "null", Values: 4},
		{Column: "amount", Rule: "decimal.scale", Action: "round", Values: 5, Repeated: 1},
	}
	if !slices.Equal(got["orders"], wantOrders) {
		t.Errorf("orders conformed = %+v, want %+v", got["orders"], wantOrders)
	}
	wantUsers := []filament.ConformedValues{{Column: "born", Rule: "temporal.range", Action: "null", Values: 1}}
	if !slices.Equal(got["users"], wantUsers) {
		t.Errorf("users conformed = %+v, want %+v", got["users"], wantUsers)
	}
	// The counts ride beside the batch totals without disturbing them.
	for _, r := range state.Resources {
		if r.Resource == "orders" && (r.Records != 10 || r.AlteredValues() != 8) {
			t.Errorf("orders records=%d altered=%d, want 10 and 8", r.Records, r.AlteredValues())
		}
	}
}

func TestConformanceSnapshotsAreBatchedAndReplaySafe(t *testing.T) {
	m, ds, _ := clocked(t)
	env := events.Envelope{Tenant: "t1", Run: "r1", Resource: "users"}
	snapshot := func(n int64) []filament.ConformedValues {
		return []filament.ConformedValues{{Column: "name", Rule: "text.length", Action: "truncate", Values: n}}
	}
	for i := int64(1); i <= 40; i++ {
		deliver(t, m, uint64(i*2), events.BatchConformed, env, events.BatchConformedEvent{Totals: snapshot(i)})
		deliver(t, m, uint64(i*2+1), events.BatchWritten, env, events.BatchWrittenEvent{Records: 1})
	}
	if ds.saves != 1 {
		t.Fatalf("%d saves within a flush interval", ds.saves)
	}
	deliver(t, m, 82, events.Heartbeat, env, events.HeartbeatEvent{})
	// A redelivery after a crash can have an unseen sequence but an
	// already persisted cumulative count.
	deliver(t, m, 83, events.BatchConformed, env, events.BatchConformedEvent{Totals: snapshot(40)})
	deliver(t, m, 84, events.Heartbeat, env, events.HeartbeatEvent{})
	check := func(n int64) {
		t.Helper()
		r, err := ds.Store.LoadRun(t.Context(), "t1", "r1")
		if err != nil || len(r.Resources) != 1 || r.Resources[0].AlteredValues() != n {
			t.Fatalf("want %d: %+v %v", n, r.Resources, err)
		}
	}
	check(40)
	terminal := events.RunCompletedEvent{Records: 42, Resources: []events.ResourceTotal{{Resource: "users", Conformed: snapshot(42)}}}
	deliver(t, m, 90, events.RunCompleted, env, terminal)
	deliver(t, m, 90, events.RunCompleted, env, terminal)
	check(42)
}
