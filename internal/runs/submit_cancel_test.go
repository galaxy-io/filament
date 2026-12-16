package runs

import (
	"context"
	"errors"
	"testing"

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
