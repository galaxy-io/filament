package reaper

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
)

func TestDeadNeedsDispatchEvidenceForRequested(t *testing.T) {
	for _, tt := range []struct {
		status   filament.RunStatus
		workload filament.Workload
		want     bool
	}{
		{filament.RunRunning, filament.WorkloadAbsent, true},
		{filament.RunRunning, filament.WorkloadActive, false},
		{filament.RunRunning, filament.WorkloadFinished, true},
		{filament.RunRequested, filament.WorkloadAbsent, false},
		{filament.RunRequested, filament.WorkloadActive, false},
		{filament.RunRequested, filament.WorkloadFinished, true},
		{filament.RunPartial, filament.WorkloadFinished, false},
	} {
		if got := dead(tt.status, tt.workload); got != tt.want {
			t.Errorf("dead(%v, %v) = %v, want %v", tt.status, tt.workload, got, tt.want)
		}
	}
}

// A reap decided by staleness alone cannot show that the worker stopped, so
// its failure says so. A workload probe that finds no live workload can.
func TestReapMarksAFailureWithoutWorkloadEvidence(t *testing.T) {
	for _, tt := range []struct {
		name     string
		probe    WorkloadProbe
		unproven bool
	}{
		{name: "staleness only", unproven: true},
		{name: "workload gone", probe: func(context.Context, filament.RunID) (filament.Workload, error) {
			return filament.WorkloadAbsent, nil
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := sqlite.NewMemory()
			if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunRunning}); err != nil {
				t.Fatal(err)
			}
			bus := inproc.New()
			sub, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sub.Close() }()
			m := New(WithWorkloadProbe(tt.probe))
			m.ds, m.bus = store, bus
			if err := m.reap(ctx, time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			select {
			case msg := <-sub.C():
				f, err := events.Decode(msg)
				if err != nil {
					t.Fatal(err)
				}
				d, ok := f.Data.(events.RunFailedEvent)
				if !ok || d.Unproven != tt.unproven {
					t.Fatalf("published %T %+v, want a failure with unproven %v", f.Data, f.Data, tt.unproven)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the stale run was not reaped")
			}
		})
	}
}
