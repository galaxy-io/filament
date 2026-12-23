package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/galaxy-io/filament"
	oauthsecrets "github.com/galaxy-io/filament/oauth/secrets"
)

// ErrAttemptNotClaimed reports that the claim failed, so this process never
// ran the attempt.
var ErrAttemptNotClaimed = errors.New("continuous attempt not claimed")

// ErrCleanupUnproven reports that the attempt returned without proof that its
// sink went quiet, so a destination write may still be in flight.
var ErrCleanupUnproven = errors.New("continuous cleanup unproven")

// ExecuteContinuousAttempt executes a supervisor-admitted identity exactly once.
// It never allocates an attempt or falls back to a bounded lifecycle.
func ExecuteContinuousAttempt(ctx context.Context, deps Deps, spec filament.RunSpec) (err error) {
	store := deps.StreamStore
	if store == nil {
		return filament.ErrContinuousDisabled
	}
	if spec.Options.Execution.Normalize() != filament.ExecutionContinuous {
		return errors.New("continuous dispatch requires continuous execution")
	}
	if err := spec.ValidateStreamAttempt(); err != nil {
		return err
	}
	lease := filament.LeaseToken{Tenant: spec.Tenant, Attempt: *spec.StreamAttempt}
	if err := store.ClaimStreamAttempt(ctx, lease); err != nil {
		return fmt.Errorf("%w: %w", ErrAttemptNotClaimed, err)
	}
	return executeClaimedAttempt(ctx, deps, spec, nil)
}

// executeClaimedAttempt releases the lease even when connector resolution
// fails before the epoch runner installs its own cleanup.
func executeClaimedAttempt(ctx context.Context, deps Deps, spec filament.RunSpec, em *emitter) (err error) {
	store := deps.StreamStore
	lease := filament.LeaseToken{Tenant: spec.Tenant, Attempt: *spec.StreamAttempt}
	entered := false
	defer func() {
		if !entered {
			c, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultDrainTimeout)
			defer cancel()
			reason := ""
			if err != nil {
				reason = err.Error()
			}
			err = errors.Join(err, store.EndAttempt(c, filament.EndAttemptRequest{Lease: lease, Termination: filament.AttemptClean, Reason: reason}))
		}
	}()
	if err := ResolveConfigRefs(ctx, deps.Secrets, &spec); err != nil {
		return err
	}
	source, err := deps.Sources.Resolve(spec.Source.Connector)
	if err != nil {
		return err
	}
	if err := oauthsecrets.Bind(source, filament.NewConfig(spec.Source.Config), deps.Secrets, spec.Tenant, spec.Source.SecretRefs); err != nil {
		return err
	}
	if spec.Options.DrainToHead {
		if err := bindReplicationStream(ctx, deps.DataStore, source, &spec); err != nil {
			return err
		}
	}
	sink, err := deps.Sinks.Resolve(spec.Sink.Connector)
	if err != nil {
		return err
	}
	codecs, ok := source.(filament.StreamSource)
	if !ok {
		return errors.New("continuous source must resolve position codecs")
	}
	boundary, err := continuousBoundary(spec.Options, sink, filament.NewConfig(spec.Sink.Config))
	if err != nil {
		return err
	}
	cfg := ContinuousConfig{Bus: deps.Bus, Log: deps.Log, Metrics: deps.Metrics, Enabled: true, Spec: spec, Store: store, Source: source, Sink: sink, NewSink: func() (filament.Sink, error) { return deps.Sinks.Resolve(spec.Sink.Connector) }, Codecs: codecs, Boundary: boundary, LeaseTTL: DefaultLeaseTTL, DrainTimeout: DefaultDrainTimeout, Functions: deps.Functions, FunctionBatch: deps.FunctionBatch}
	cfg.DrainToHead = spec.Options.DrainToHead
	cfg.events = em
	if cfg.DrainToHead {
		cfg.onDrained = func(ctx context.Context) { cleanupRetiredReplicationStreams(ctx, deps, spec, source) }
	}
	if err := validateContinuous(cfg); err != nil {
		return err
	}
	entered = true
	return runStreamAttempt(ctx, cfg)
}

// LoadContinuousAttempt binds a worker to the immutable execution dispatched to
// it, refusing stale Jobs even when they refer to the same logical run.
func LoadContinuousAttempt(ctx context.Context, store filament.StreamRuntimeStore, state filament.RunState, executionID string) (filament.RunSpec, error) {
	req, err := state.StreamStateRequest()
	if err != nil {
		return filament.RunSpec{}, err
	}
	current, err := store.LoadStreamState(ctx, req)
	if err != nil {
		return filament.RunSpec{}, err
	}
	if current.Run != state.Run || current.Attempt == nil || current.Attempt.Spec.ExecutionID != executionID || current.Attempt.EndedAt != nil {
		return filament.RunSpec{}, filament.ErrFenced
	}
	return current.Attempt.Spec, nil
}

// continuousBoundary uses the persisted run override when present, then the
// sink's configured boundary, then its preferred boundary. Defaults amortize
// certification and, for finite-session sinks, connection and DDL setup.
func continuousBoundary(options filament.RunOptions, sink filament.Sink, cfg filament.Config) (filament.Boundary, error) {
	if options.EpochBoundary != nil {
		return *options.EpochBoundary, nil
	}
	if bounded, ok := sink.(filament.EpochBounded); ok {
		return bounded.EpochBoundary(cfg)
	}
	caps := sink.Spec().Capabilities
	if caps.PreferredEpochBoundary != nil {
		return *caps.PreferredEpochBoundary, nil
	}
	if caps.ReusableSession {
		return filament.Boundary{MaxRecords: 1000, MaxWait: time.Second, MaxAge: time.Second}, nil
	}
	return filament.Boundary{MaxRecords: 100_000, MaxWait: 30 * time.Second, MaxAge: 30 * time.Second}, nil
}
