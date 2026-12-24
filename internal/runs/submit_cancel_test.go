package runs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
)

type cancelOnPublish struct {
	eventbus.Bus
	cancel context.CancelFunc
}

func (b cancelOnPublish) Publish(ctx context.Context, subject string, payload any) error {
	b.cancel()
	return b.Bus.Publish(ctx, subject, payload)
}

// A caller that goes away while the trigger is being published must not leave
// an undispatched run holding the pipeline route.
func TestSubmitCanceledDuringDispatchReleasesRoute(t *testing.T) {
	store := sqlite.NewMemory()
	bus := inproc.New()
	req := func(key string) filament.RunSubmission {
		return filament.RunSubmission{Request: filament.RunRequest{
			Tenant: filament.DefaultTenantID, IdempotencyKey: key,
			PipelineID: "p", PipelineVersionID: "v", CheckpointRoute: "src->snk",
		}}
	}
	ctx, cancel := context.WithCancel(t.Context())
	_, err := Submit(ctx, cancelOnPublish{bus, cancel}, store, req("a"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("first submit error = %v, want canceled", err)
	}
	if _, err := Submit(t.Context(), bus, store, req("b")); err != nil {
		t.Fatalf("next submit on a healthy bus: %v", err)
	}
}

// lostAck delivers the trigger and lets the run start, then reports the
// cancellation that ended the wait for the broker's acknowledgment.
type lostAck struct {
	eventbus.Bus
	cancel context.CancelFunc
	start  func()
}

func (b lostAck) Publish(ctx context.Context, subject string, payload any) error {
	if err := b.Bus.Publish(ctx, subject, payload); err != nil {
		return err
	}
	b.start()
	b.cancel()
	return ctx.Err()
}

// A run that started before its trigger's acknowledgment was lost keeps its row.
func TestSubmitKeepsRunStartedBeforeLostAck(t *testing.T) {
	store := sqlite.NewMemory()
	req := filament.RunRequest{Tenant: filament.DefaultTenantID, IdempotencyKey: "a"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	start := func() {
		run, err := store.LoadRun(t.Context(), req.Tenant, IDFor(req))
		if err != nil {
			t.Fatal(err)
		}
		run.Status, run.StartedAt = filament.RunRunning, time.Now()
		if err := store.SaveRun(t.Context(), run); err != nil {
			t.Fatal(err)
		}
	}
	id, err := Submit(ctx, lostAck{inproc.New(), cancel, start}, store, filament.RunSubmission{Request: req})
	if err != nil {
		t.Fatalf("submit error = %v, want the dispatched run", err)
	}
	run, err := store.LoadRun(t.Context(), req.Tenant, id)
	if err != nil || run.Status != filament.RunRunning {
		t.Fatalf("run status = %v, error = %v, want it still running", run.Status, err)
	}
}
