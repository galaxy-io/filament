package tracker

import (
	"context"
	"errors"
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/events"
)

// A change-stream position is promoted to the pipeline checkpoint only after
// the run commits (see persistCheckpoint), so until then it lives in the
// tracker's memory. The tracker acks each batch.written fact once it has
// folded it, and an acked fact is never redelivered, so a restart between the
// last batch and the terminal fact would otherwise drop the position and the
// completed run would leave the old one behind.
//
// To survive that, every folded position is also saved under the run before its
// fact is acked, in the run-scoped checkpoint row. No reader resumes from that
// row for a routed run: the runner resumes from the pipeline checkpoint, which
// moves only when a terminal fact promotes the position (adoptTentativeStreams).
//
// The saved position belongs to one attempt. Every terminal fact clears it once
// the run's progress is settled (clearTentativeStreams), so a later attempt of
// the same run starts from the pipeline checkpoint, not from rows an earlier
// attempt rolled back, and a redelivered terminal fact has nothing to promote.

// routeOf returns the part of a run request that decides how a resource's
// checkpoint is keyed and read, so the tracker can keep it per run without
// holding the whole request.
func routeOf(r filament.RunRequest) filament.RunRequest {
	return filament.RunRequest{
		PipelineID: r.PipelineID, PipelineVersionID: r.PipelineVersionID,
		CheckpointRoute: r.CheckpointRoute, ReplicationStream: r.ReplicationStream,
		IngestionTypes: r.IngestionTypes,
	}
}

// clearedMode marks a saved position that was discarded. It is not a stream
// cursor, so checkpoint.ParseStream rejects it.
const clearedMode = "cleared"

// streamPosition identifies a saved stream position.
type streamPosition struct {
	lsn string
	seq uint64
}

// holdsStreamPosition reports whether the resource reads a change stream whose
// position is promoted across runs only after the run commits. A run with no
// pipeline route has no cross-run checkpoint (the next run has its own run-scoped
// checkpoint), so nothing is held for it.
func holdsStreamPosition(r filament.RunRequest, resource string) bool {
	if _, ok := r.ResourceCheckpointKey(resource); !ok {
		return false
	}
	return filament.SourcePolicyForIngestion(filament.TypeFor(r.IngestionTypes, resource)).Mode == filament.ModeCDC
}

// holdsStream is holdsStreamPosition for a run the tracker has stored. A run
// the store does not hold yet has no request to route by, and a worker only
// executes a run that is already persisted, so nothing is held for it.
func (m *Module) holdsStream(ctx context.Context, tenant filament.TenantID, run filament.RunID, resource string) (bool, error) {
	info, known, err := m.runInfo(ctx, tenant, run)
	if err != nil || !known {
		return false, err
	}
	return holdsStreamPosition(info.route, resource), nil
}

// mayHoldStreams reports whether the run can hold a stream position at all: it
// replicates a change stream on a versioned route. It reads the cached run
// info, so a run with no such resource costs its terminal fact no extra store
// read.
func (m *Module) mayHoldStreams(ctx context.Context, tenant filament.TenantID, run filament.RunID) (bool, error) {
	info, known, err := m.runInfo(ctx, tenant, run)
	if err != nil || !known {
		return false, err
	}
	_, routed := info.route.ResourceCheckpointKey("-")
	return routed && filament.IsCDC(info.route.IngestionTypes), nil
}

// isStreamDelta reports whether a batch's checkpoint delta is a stream position.
func isStreamDelta(cp *filament.CheckpointData) bool {
	return cp != nil && checkpoint.DecodeDelta(cp).Kind == checkpoint.DeltaStream
}

// foldStreamDurably folds a stream delta like foldCursor and, for a position
// held until the run commits, saves the folded position under the run before
// the caller acks the fact. An error naks the fact. Folding is idempotent for a
// redelivery, since a stream delta that ties the folded position replaces it
// with itself. Other cursor kinds are not folded here: a bitmap fold consumes
// its completion when it runs, so it must wait until the fact's totals are
// saved, as foldBatch orders it.
func (m *Module) foldStreamDurably(ctx context.Context, env events.Envelope, cp *filament.CheckpointData) (filament.Checkpoint, bool, error) {
	if err := m.seedStream(ctx, env); err != nil {
		return nil, false, err
	}
	merged, persist := m.foldCursor(ctx, env, cp)
	if err := m.saveTentativeStream(ctx, env, merged); err != nil {
		return nil, false, err
	}
	return merged, persist, nil
}

// routeStreamCheckpoint reads the pipeline checkpoint a routed CDC resource
// resumes from. Only a missing checkpoint reads as nil. Any other failure is
// returned, because treating it as missing would let a saved position be
// promoted over a newer one another run committed.
func (m *Module) routeStreamCheckpoint(ctx context.Context, tenant filament.TenantID, req filament.RunRequest, resource string) (filament.Checkpoint, error) {
	key, ok := req.ResourceCheckpointKey(resource)
	if !ok {
		return nil, nil
	}
	state, err := m.ds.LoadResourceCheckpoint(ctx, tenant, key)
	if errors.Is(err, filament.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load route checkpoint for resource %q: %w", resource, err)
	}
	return state.Checkpoint, nil
}

// newestStream returns the newest of the resource's pipeline checkpoint and the
// position this run saved, or nil when it has neither.
func (m *Module) newestStream(ctx context.Context, env events.Envelope, req filament.RunRequest, resource string) (filament.Checkpoint, error) {
	saved, err := m.savedStream(ctx, env, resource)
	if err != nil {
		return nil, err
	}
	route, err := m.routeStreamCheckpoint(ctx, env.Tenant, req, resource)
	if err != nil {
		return nil, err
	}
	if saved == nil {
		return route, nil
	}
	newest := checkpoint.MergeStream(route, saved)
	if m.log != nil {
		savedLSN, savedSeq, _ := checkpoint.ParseStream(saved)
		if lsn, seq, _ := checkpoint.ParseStream(newest); lsn != savedLSN || seq != savedSeq {
			m.log.Debug("saved stream position is behind the route checkpoint and was not used",
				filament.Field{Key: "event.name", Value: "tracker.checkpoint.saved_position_superseded"},
				filament.Field{Key: "run_id", Value: string(env.Run)},
				filament.Field{Key: "resource_name", Value: resource})
		}
	}
	return newest, nil
}

// seedStream starts the resource's accumulated position from the newest of the
// pipeline checkpoint and the position this run saved before a restart. Folding
// from the pipeline checkpoint alone would let a late, older batch overwrite a
// newer position that was acked before the restart.
func (m *Module) seedStream(ctx context.Context, env events.Envelope) error {
	key := ckKey{env.Run, env.Resource}
	m.mu.Lock()
	seeded := m.cp[key] != nil
	m.mu.Unlock()
	if seeded {
		return nil
	}
	info, known, err := m.runInfo(ctx, env.Tenant, env.Run)
	if err != nil || !known || !holdsStreamPosition(info.route, env.Resource) {
		return err
	}
	base, err := m.newestStream(ctx, env, info.route, env.Resource)
	if err != nil || base == nil {
		return err
	}
	m.mu.Lock()
	if m.cp[key] == nil {
		m.cp[key] = base
	}
	m.mu.Unlock()
	return nil
}

// saveTentativeStream saves a folded stream position under the run. It does
// nothing for a position that is not held until the run commits.
func (m *Module) saveTentativeStream(ctx context.Context, env events.Envelope, cp filament.Checkpoint) error {
	if cp == nil {
		return nil
	}
	lsn, seq, ok := checkpoint.ParseStream(cp)
	if !ok {
		return nil
	}
	key := ckKey{env.Run, cp.Resource()}
	pos := streamPosition{lsn: lsn, seq: seq}
	m.mu.Lock()
	unchanged := m.saved[key] == pos
	m.mu.Unlock()
	if unchanged {
		return nil
	}
	held, err := m.holdsStream(ctx, env.Tenant, env.Run, cp.Resource())
	if err != nil || !held {
		return err
	}
	if err := m.recordResource(ctx, env, cp.Resource()); err != nil {
		return err
	}
	if err := m.ds.SaveCheckpoint(ctx, env.Tenant, env.Run, cp); err != nil {
		m.observeCheckpointFailure(ctx)
		if m.log != nil {
			m.log.Error("stream position save failed", err,
				filament.Field{Key: "event.name", Value: "tracker.checkpoint.persist_failed"},
				filament.Field{Key: "run_id", Value: string(env.Run)},
				filament.Field{Key: "resource_name", Value: cp.Resource()})
		}
		return fmt.Errorf("save stream position for resource %q: %w", cp.Resource(), err)
	}
	m.mu.Lock()
	if m.saved == nil {
		m.saved = make(map[ckKey]streamPosition)
	}
	m.saved[key] = pos
	m.mu.Unlock()
	return nil
}

// recordResource stores the resource on the run before its position is saved,
// so the terminal fact can find the position even when no resource fact or
// totals flush reached the store, and an all-resource request has no resource
// list to name it. It is idempotent, and it writes once per resource per run in
// this process.
func (m *Module) recordResource(ctx context.Context, env events.Envelope, resource string) error {
	key := ckKey{env.Run, resource}
	m.mu.Lock()
	done := m.recorded[key]
	m.mu.Unlock()
	if done {
		return nil
	}
	if err := m.mutate(ctx, env, func(r *filament.RunState) { resourceRef(r, resource) }); err != nil {
		return fmt.Errorf("record resource %q on run: %w", resource, err)
	}
	m.mu.Lock()
	if m.recorded == nil {
		m.recorded = make(map[ckKey]bool)
	}
	m.recorded[key] = true
	m.mu.Unlock()
	return nil
}

// heldStreams lists the run's resources whose stream position is held until
// the run commits, each once. A resource failure recorded on the run is
// reported through failed.
func heldStreams(state filament.RunState) (resources []string, failed map[string]bool) {
	failed = make(map[string]bool)
	seen := make(map[string]bool)
	names := make([]string, 0, len(state.Resources)+len(state.Request.Resources))
	for _, rs := range state.Resources {
		if rs.Status == filament.RunFailed {
			failed[rs.Resource] = true
		}
		names = append(names, rs.Resource)
	}
	names = append(names, state.Request.Resources...)
	for _, resource := range names {
		if !seen[resource] && holdsStreamPosition(state.Request, resource) {
			seen[resource] = true
			resources = append(resources, resource)
		}
	}
	return resources, failed
}

// savedStream returns the stream position the run saved for the resource, or
// nil when it saved none or has cleared it.
func (m *Module) savedStream(ctx context.Context, env events.Envelope, resource string) (filament.Checkpoint, error) {
	saved, err := m.ds.LoadCheckpoint(ctx, env.Tenant, env.Run, resource)
	if errors.Is(err, filament.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load saved stream position for resource %q: %w", resource, err)
	}
	if _, _, ok := checkpoint.ParseStream(saved); !ok {
		return nil, nil
	}
	return saved, nil
}

// adoptTentativeStreams brings back, for a terminal fact that promotes
// commit-gated progress, the stream positions this run saved but the tracker no
// longer holds in memory because it restarted after folding them. The
// resources in skip, and resources the run recorded as failed, keep the
// pipeline checkpoint they already have: their writes were not committed. A
// restart makes this conservative for a failed resource that was durable on
// apply, which is read again and never skipped.
func (m *Module) adoptTentativeStreams(ctx context.Context, env events.Envelope, skip map[string]bool) error {
	if may, err := m.mayHoldStreams(ctx, env.Tenant, env.Run); err != nil || !may {
		return err
	}
	state, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	resources, failed := heldStreams(state)
	for _, resource := range resources {
		key := ckKey{env.Run, resource}
		m.mu.Lock()
		held := m.cp[key] != nil
		m.mu.Unlock()
		if held || skip[resource] || failed[resource] {
			continue
		}
		saved, err := m.savedStream(ctx, env, resource)
		if err != nil {
			return err
		}
		if saved == nil {
			continue
		}
		// Promote the newest of the two, as seedStream folds them, so a
		// position another run already committed is never moved back. A
		// failed read stops here, before any position is promoted or cleared.
		newest, err := m.newestStream(ctx, env, state.Request, resource)
		if err != nil {
			return err
		}
		m.mu.Lock()
		if m.cp[key] == nil {
			m.cp[key] = newest
		}
		m.mu.Unlock()
	}
	return nil
}

// clearTentativeStreams discards the positions the run saved, once its terminal
// fact has promoted what the run committed. The datastore has no run-scoped
// delete, so a saved position is overwritten with a clearedMode cursor. Only the
// tracker reads a routed run's run-scoped stream checkpoint, and it ignores
// anything ParseStream rejects.
func (m *Module) clearTentativeStreams(ctx context.Context, env events.Envelope) error {
	if may, err := m.mayHoldStreams(ctx, env.Tenant, env.Run); err != nil || !may {
		return err
	}
	state, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	resources, _ := heldStreams(state)
	for _, resource := range resources {
		if err := m.clearSavedStream(ctx, env, resource); err != nil {
			return err
		}
	}
	return nil
}

// resetStreams drops the positions an earlier attempt of the run left behind,
// when a worker starts. A crashed worker is retried under the same run, and no
// terminal fact settles the attempt it lost, so its uncommitted positions are
// still saved and held. The new attempt resumes from the pipeline checkpoint,
// so those positions would outrank its own batches.
func (m *Module) resetStreams(ctx context.Context, env events.Envelope) error {
	if may, err := m.mayHoldStreams(ctx, env.Tenant, env.Run); err != nil || !may {
		return err
	}
	state, err := m.ds.LoadRun(ctx, env.Tenant, env.Run)
	if errors.Is(err, filament.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	resources, _ := heldStreams(state)
	for _, resource := range resources {
		m.mu.Lock()
		key := ckKey{env.Run, resource}
		delete(m.cp, key)
		delete(m.since, key)
		m.mu.Unlock()
		if err := m.clearSavedStream(ctx, env, resource); err != nil {
			return err
		}
	}
	return nil
}

// clearSavedStream discards the position the run saved for one resource. It
// touches only a resource whose position the tracker holds. For any other run
// the run-scoped row is the resource's own resume cursor.
func (m *Module) clearSavedStream(ctx context.Context, env events.Envelope, resource string) error {
	held, err := m.holdsStream(ctx, env.Tenant, env.Run, resource)
	if err != nil || !held {
		return err
	}
	saved, err := m.savedStream(ctx, env, resource)
	if err != nil {
		return err
	}
	if saved == nil {
		// Nothing is saved, so the remembered position is stale. A clear that
		// committed its marker but reported a failure leaves it behind, and it
		// would make the next batch at that position skip its save.
		m.mu.Lock()
		delete(m.saved, ckKey{env.Run, resource})
		m.mu.Unlock()
		return nil
	}
	cleared := filament.NewCheckpoint(resource).Set("mode", clearedMode)
	if err := m.ds.SaveCheckpoint(ctx, env.Tenant, env.Run, cleared); err != nil {
		return fmt.Errorf("clear saved stream position for resource %q: %w", resource, err)
	}
	m.mu.Lock()
	delete(m.saved, ckKey{env.Run, resource})
	m.mu.Unlock()
	return nil
}
