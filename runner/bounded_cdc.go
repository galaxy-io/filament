package runner

import (
	"context"
	"errors"

	"github.com/galaxy-io/filament"
)

// runBoundedCDC keeps the bounded control subscription and single lifecycle
// emitter while the claimed attempt owns the log and the sink.
func runBoundedCDC(ctx context.Context, deps Deps, spec filament.RunSpec, control *runControl, em *emitter) error {
	store, ok := deps.DataStore.(filament.BoundedCDCStore)
	if !ok || spec.ReplicationStream == nil || !filament.IsCDC(spec.IngestionTypes) {
		return errors.New("bounded CDC requires a durable stream admission")
	}
	req := filament.StreamStateRequest{Tenant: spec.Tenant, Stream: *spec.ReplicationStream}
	a, err := store.ClaimBoundedAttempt(ctx, req, spec.Run, DefaultLeaseTTL)
	if errors.Is(err, filament.ErrFenced) || errors.Is(err, filament.ErrTakeoverBlocked) {
		// Redelivered triggers cannot publish a second lifecycle.
		return nil
	}
	if err != nil {
		return err
	}
	a.Spec.StartedAt = startedAtFor(spec)
	if err := admit(em, a.Spec.StartedAt); err != nil {
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultDrainTimeout)
		defer cancel()
		return errors.Join(err, store.EndAttempt(c, filament.EndAttemptRequest{Lease: a.Lease, Termination: filament.AttemptClean, Reason: filament.AttemptReasonStartFailed}))
	}
	deps.StreamStore = store
	err = executeClaimedAttempt(ctx, deps, a.Spec, em)
	if signal := control.seal(); stoppedByControl(ctx, err, signal) && !errors.Is(err, ErrCleanupUnproven) {
		if signal == controlPause {
			em.paused(true)
		} else {
			em.canceled()
		}
		return nil
	}
	if err == nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		em.failed(err, spec.Resources, false)
	} else {
		em.completed(spec.Resources)
	}
	return nil
}
