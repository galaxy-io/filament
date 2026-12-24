package server

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
)

// A terminal fact for a run that is already terminal is late, such as the
// completion of a run the reaper failed. The tail waits for the tracker to fold
// it and reports the status the run is stored with, which the tracker may have
// kept failed.
func TestAwaitTerminalPersistedWaitsForALateFold(t *testing.T) {
	for _, tt := range []struct {
		name   string
		folded filament.RunStatus
	}{
		{name: "the late completion is accepted", folded: filament.RunCompleted},
		{name: "the late completion is refused", folded: filament.RunFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := sqlite.NewMemory()
			reaped := filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunFailed, Error: "reaped"}
			if err := store.SaveRun(ctx, reaped); err != nil {
				t.Fatal(err)
			}
			api := New(nil, store, nil, nil)
			folded := make(chan error, 1)
			go func() {
				time.Sleep(50 * time.Millisecond)
				state := reaped
				state.Status, state.Error = tt.folded, "folded late"
				folded <- store.SaveRun(ctx, state)
			}()
			state, err := api.awaitTerminalPersisted(ctx, "tenant", "run-a", filament.RunCompleted)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-folded; err != nil {
				t.Fatal(err)
			}
			if state.Status != tt.folded || state.Error != "folded late" {
				t.Fatalf("tail saw %v %q, want the late fold's %v", state.Status, state.Error, tt.folded)
			}
		})
	}
}

// The common case returns as soon as the run is stored with the fact's status.
func TestAwaitTerminalPersistedReturnsOnTheFactsStatus(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	if err := store.SaveRun(ctx, filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunCompleted}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	state, err := New(nil, store, nil, nil).awaitTerminalPersisted(ctx, "tenant", "run-a", filament.RunCompleted)
	if err != nil || state.Status != filament.RunCompleted {
		t.Fatalf("state %v, err %v", state.Status, err)
	}
	if took := time.Since(start); took >= lateFoldWait {
		t.Fatalf("took %v, want no wait", took)
	}
}
