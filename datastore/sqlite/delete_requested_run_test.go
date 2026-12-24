package sqlite_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
)

func TestDeleteRequestedRun(t *testing.T) {
	ctx := context.Background()
	store := sqlite.NewMemory()
	for i, tc := range []struct {
		name   string
		change func(*filament.RunState)
		want   bool
	}{
		{"requested", func(*filament.RunState) {}, true},
		{"requested with a start stamp", func(r *filament.RunState) { r.StartedAt = time.Now() }, false},
		{"running", func(r *filament.RunState) { r.Status, r.StartedAt = filament.RunRunning, time.Now() }, false},
		{"canceled before it started", func(r *filament.RunState) { r.Status = filament.RunCanceled }, false},
		{"scheduled", func(r *filament.RunState) { r.Status = filament.RunScheduled }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := filament.RunState{
				Run: filament.RunID(fmt.Sprintf("20000000-0000-4000-8000-0000000009%02d", i)), Tenant: filament.DefaultTenantID,
				Status: filament.RunRequested, Request: filament.RunRequest{Tenant: filament.DefaultTenantID},
			}
			tc.change(&run)
			if err := store.CreateRun(ctx, run); err != nil {
				t.Fatal(err)
			}
			deleted, err := store.DeleteRequestedRun(ctx, run.Tenant, run.Run)
			if err != nil || deleted != tc.want {
				t.Fatalf("deleted = %v, error = %v, want %v", deleted, err, tc.want)
			}
			_, err = store.LoadRun(ctx, run.Tenant, run.Run)
			if gone := errors.Is(err, filament.ErrNotFound); gone != tc.want || (err != nil && !gone) {
				t.Fatalf("load error = %v, want the run gone: %v", err, tc.want)
			}
		})
	}
	if deleted, err := store.DeleteRequestedRun(ctx, filament.DefaultTenantID, "20000000-0000-4000-8000-000000000999"); err != nil || deleted {
		t.Fatalf("missing run: deleted = %v, error = %v", deleted, err)
	}
}
