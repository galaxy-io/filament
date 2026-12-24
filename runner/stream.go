package runner

import (
	"context"
	"fmt"
	"time"

	"github.com/galaxy-io/filament"
)

const replicationCleanupWait = 30 * time.Second

// streamCheckWait bounds confirming a run's stream before it commits.
const streamCheckWait = 10 * time.Second

// bindReplicationStream loads the stream admitted with the run and lets the
// connector add its runtime-only consumer configuration.
func bindReplicationStream(ctx context.Context, ds filament.DataStore, src filament.Source, spec *filament.RunSpec) error {
	if spec.ReplicationStream == nil || spec.ReplicationStream.ID == "" {
		return nil
	}
	streamRef := spec.ReplicationStream
	store, ok := ds.(filament.ReplicationStreamStore)
	if !ok {
		return fmt.Errorf("datastore does not support replication stream %q", streamRef.ID)
	}
	planner, ok := src.(filament.ReplicationStreamPlanner)
	if !ok {
		return fmt.Errorf("source %q cannot bind replication stream %q", spec.Source.Connector, streamRef.ID)
	}
	stream, err := store.LoadReplicationStream(ctx, streamRef.ID)
	if err != nil {
		return fmt.Errorf("load replication stream %q: %w", streamRef.ID, err)
	}
	if stream.Status != filament.ReplicationStreamActive || stream.Generation != streamRef.Generation {
		return fmt.Errorf("replication stream %q generation %d is no longer active", streamRef.ID, streamRef.Generation)
	}
	spec.Source.Config, err = planner.BindReplicationStream(spec.Source.Config, stream)
	if err != nil {
		return fmt.Errorf("bind replication stream %q: %w", streamRef.ID, err)
	}
	return nil
}

// confirmReplicationStream refuses the commit of a change run that has lost its
// stream. Where the dispatcher cannot prove a worker stopped, the reaper may
// fail a run that is still executing, and the control plane then gives its
// stream up. A position committed afterwards would sit on a stream that no
// later run resumes from. The store refuses such a position too, which closes
// the gap between this check and the save.
func confirmReplicationStream(ctx context.Context, deps Deps, spec filament.RunSpec, plan filament.IngestionPlan) error {
	if !plan.RequiresCDC {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, streamCheckWait)
	defer cancel()
	if err := activeReplicationStream(ctx, deps.DataStore, spec); err != nil {
		return fmt.Errorf("%w, so its position is not committed", err)
	}
	return nil
}

// activeReplicationStream fails when the run's replication stream is no longer
// active, or cannot be read. A run without one, or a store that keeps none,
// passes.
func activeReplicationStream(ctx context.Context, ds filament.DataStore, spec filament.RunSpec) error {
	if spec.ReplicationStream == nil || spec.ReplicationStream.ID == "" {
		return nil
	}
	store, ok := ds.(filament.ReplicationStreamStore)
	if !ok {
		return nil
	}
	stream, err := store.LoadReplicationStream(ctx, spec.ReplicationStream.ID)
	if err != nil {
		return fmt.Errorf("confirm replication stream %q: %w", spec.ReplicationStream.ID, err)
	}
	if stream.Status != filament.ReplicationStreamActive {
		return fmt.Errorf("%w: the control plane retired %q while the run was executing", filament.ErrStreamRetired, stream.ID)
	}
	return nil
}

// cleanupRetiredReplicationStreams releases predecessor consumers only after
// the successor has committed. Consumers on a different connection are left
// for explicit operator cleanup because this source is not configured for that
// system anymore. The run's own stream is never its predecessor: the control
// plane can retire it once the run has ended, such as when the pipeline is
// deleted, and then releases it itself. Dropping it here too would race that
// release.
func cleanupRetiredReplicationStreams(ctx context.Context, deps Deps, spec filament.RunSpec, src filament.Source) {
	if spec.ReplicationStream == nil || spec.ReplicationStream.ID == "" || deps.DataStore == nil {
		return
	}
	store, ok := deps.DataStore.(filament.ReplicationStreamStore)
	if !ok {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), replicationCleanupWait)
	defer cancel()
	retiredStreams, err := store.ListRetiredReplicationStreams(cleanupCtx, spec.PipelineID, spec.CheckpointRoute)
	if err != nil {
		if deps.Log != nil {
			deps.Log.Warn("retired replication consumers could not be listed",
				filament.Field{Key: "event.name", Value: "runner.replication.cleanup_list_failed"},
				filament.Field{Key: "error", Value: err.Error()})
		}
		return
	}
	if len(retiredStreams) == 0 {
		return
	}
	cleaner, ok := src.(filament.ReplicationStreamCleaner)
	if !ok {
		if deps.Log != nil {
			deps.Log.Warn("source cannot clean retired replication consumers",
				filament.Field{Key: "event.name", Value: "runner.replication.cleanup_unsupported"})
		}
		return
	}
	for _, retired := range retiredStreams {
		if retired.ID == spec.ReplicationStream.ID {
			continue
		}
		if retired.SourceConnectionID != spec.SourceConnectionID {
			if deps.Log != nil {
				deps.Log.Warn("retired replication consumer requires cleanup on its original connection",
					filament.Field{Key: "event.name", Value: "runner.replication.cleanup_deferred"},
					filament.Field{Key: "replication_stream_id", Value: retired.ID},
					filament.Field{Key: "consumer_name", Value: retired.ConsumerName})
			}
			continue
		}
		if err := cleaner.CleanupReplicationStream(cleanupCtx, retired); err != nil {
			if deps.Log != nil {
				deps.Log.Warn("retired replication consumer cleanup failed",
					filament.Field{Key: "event.name", Value: "runner.replication.cleanup_failed"},
					filament.Field{Key: "replication_stream_id", Value: retired.ID},
					filament.Field{Key: "consumer_name", Value: retired.ConsumerName},
					filament.Field{Key: "error", Value: err.Error()})
			}
			continue
		}
		if err := store.MarkReplicationStreamCleaned(cleanupCtx, retired.ID); err != nil && deps.Log != nil {
			deps.Log.Warn("retired replication consumer cleanup could not be recorded",
				filament.Field{Key: "event.name", Value: "runner.replication.cleanup_mark_failed"},
				filament.Field{Key: "replication_stream_id", Value: retired.ID},
				filament.Field{Key: "error", Value: err.Error()})
		}
	}
}
