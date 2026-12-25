package tracker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
	runcommands "github.com/galaxy-io/filament/internal/runs"
)

// applyCommand folds a pause, resume, or cancel accepted for a run that is not
// executing. The transition is planned from the status loaded here, and folds
// run one at a time, so no other fold can save a status it read before the
// command over the command's status.
//
// The outcome fact announces the transition to dispatch and the notifier. Its
// own fold finishes a paused or canceled run, as it does when a worker
// publishes it.
func (m *Module) applyCommand(ctx context.Context, env events.Envelope, seq uint64, data any) error {
	signal, ok := runcommands.CommandSignal(data)
	if !ok {
		return nil
	}
	transitions, ok := m.ds.(filament.RunTransitionStore)
	if !ok {
		// Redelivery cannot fix a missing capability, and a nak would stall
		// every later fact behind this one.
		if m.log != nil {
			m.log.Error("run command ignored", errors.New("datastore does not support run transitions"),
				filament.Field{Key: "event.name", Value: "tracker.command.unsupported"},
				filament.Field{Key: "run_id", Value: string(env.Run)})
		}
		return nil
	}
	state, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	transition, ok := runcommands.PlanTransition(state, signal)
	if !ok && (signal == filament.SignalPause && state.Status == filament.RunPaused ||
		signal == filament.SignalCancel && state.Status == filament.RunCanceled ||
		signal == filament.SignalResume && state.Status == filament.RunRequested && seq > 0 && state.ResumeCommandSeq == seq) {
		// Already applied, either by this command before a failed publish or
		// tracker restart lost its outcome, or by another pause/cancel. The
		// outcome reuses this command's envelope so the broker drops a
		// duplicate and dispatch keeps the same execution ID. A different
		// resume command carries a different sequence and falls through to
		// skip so it cannot dispatch the run twice.
		return m.publishOutcome(ctx, env, signal)
	}
	if !ok {
		// Another fact moved the run first, for example run.started before a
		// cancel. The skip tells the caller's Signal, which waits for a
		// decision on this command. A republished skip keeps its message ID.
		if m.bus != nil {
			command := events.Fact{Envelope: env, Name: runcommands.CommandName(signal)}
			if err := events.Publish(ctx, m.bus, runcommands.Skipped(command, state.Status)); err != nil {
				return fmt.Errorf("tracker: publish %s for run %q: %w", events.RunCommandSkipped.Name(), env.Run, err)
			}
		}
		if m.log != nil {
			m.log.Debug("run command not applicable",
				filament.Field{Key: "event.name", Value: "tracker.command.skipped"},
				filament.Field{Key: "run_id", Value: string(env.Run)},
				filament.Field{Key: "signal", Value: int(signal)},
				filament.Field{Key: "status", Value: int(state.Status)})
		}
		return nil
	}
	if signal == filament.SignalResume {
		transition.Options.CommandSeq = seq
	}
	if _, err := transitions.TransitionRun(ctx, env.Tenant, env.Run,
		[]filament.RunStatus{transition.From}, transition.To, transition.Options); err != nil {
		return err
	}
	return m.publishOutcome(ctx, env, signal)
}

// publishOutcome publishes the outcome fact of a folded command. A failed
// publish naks the command so redelivery republishes it from durable state.
func (m *Module) publishOutcome(ctx context.Context, env events.Envelope, signal filament.Signal) error {
	if m.bus == nil {
		return nil
	}
	outcome := runcommands.Outcome(env, signal)
	if err := events.Publish(ctx, m.bus, outcome); err != nil {
		return fmt.Errorf("tracker: publish %s for run %q: %w", outcome.Name, env.Run, err)
	}
	return nil
}

// staleOutcome reports a pause or cancel outcome whose run no longer has the
// status the command stored, because a later command already moved it. Such
// an outcome must not fold, or it would restore the earlier status.
func (m *Module) staleOutcome(ctx context.Context, f events.Fact) (bool, error) {
	var want filament.RunStatus
	switch d := f.Data.(type) {
	case events.RunPausedEvent:
		if !d.Commanded {
			return false, nil
		}
		want = filament.RunPaused
	case events.RunCanceledEvent:
		if !d.Commanded {
			return false, nil
		}
		want = filament.RunCanceled
	default:
		return false, nil
	}
	state, err := m.ds.LoadRun(ctx, f.Tenant, f.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return state.Status != want, nil
}

// applyStarted folds run.started. A worker admitted before a pause or cancel
// command folded still runs, so the tracker asks it to stop the way SignalRun
// asks a running worker, and the worker acknowledges with its own fact. The
// request is published before the fold, so a failed save redelivers both. The
// repeat reuses this fact's envelope, so it keeps the first request's message
// ID and JetStream drops it within its duplicate window. A worker that still
// receives it changes nothing, because runControl keeps the signal it already
// has. On the first start it records how long the run waited since it was
// requested.
func (m *Module) applyStarted(ctx context.Context, env events.Envelope, seq uint64) error {
	state, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if err != nil && !errors.Is(err, filament.ErrNotFound) {
		return err
	}
	if err == nil && m.bus != nil {
		stop := events.Envelope{Tenant: env.Tenant, Run: env.Run, At: env.At}
		var request events.Fact
		switch state.Status {
		case filament.RunPaused:
			request = events.NewFact(events.RunPauseRequested, stop, events.RunPauseRequestedEvent{})
		case filament.RunCanceled:
			request = events.NewFact(events.RunCancelRequested, stop, events.RunCancelRequestedEvent{})
		}
		if request.Name != "" {
			if err := events.Publish(ctx, m.bus, request); err != nil {
				return fmt.Errorf("tracker: publish %s for run %q: %w", request.Name, env.Run, err)
			}
		}
	}
	ended := endedSince(state, env.At, seq)
	var pipeline string
	var queued time.Duration
	if err := m.mutate(ctx, env, func(r *filament.RunState) {
		if r.StartedAt.IsZero() && !r.RequestedAt.IsZero() {
			pipeline, queued = r.Request.PipelineID, env.At.Sub(r.RequestedAt)
		}
		if !ended {
			r.Status = filament.RunRunning
		}
		// The store keeps the first stamp, so a redelivered fact cannot move it.
		r.StartedAt = env.At
	}); err != nil {
		return err
	}
	m.observeQueue(ctx, pipeline, queued)
	return nil
}

// endedSince reports whether the run already holds an outcome of the execution
// that started at the given time and sequence, so a redelivered start must not
// reopen it. The times cover outcomes saved without a sequence.
func endedSince(run filament.RunState, at time.Time, seq uint64) bool {
	if seq > 0 && seq <= run.OutcomeSeq {
		return true
	}
	switch run.Status {
	case filament.RunCompleted, filament.RunFailed, filament.RunPartial:
		return run.EndedAt != nil && !at.After(*run.EndedAt)
	default:
		return false
	}
}
