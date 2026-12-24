package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
	"github.com/galaxy-io/filament/internal/continuity"
	"github.com/galaxy-io/filament/streamkit"
)

// abandonedStreamAge is how long a bounded stream may go without a saved
// position before admission replaces it. The release sweep waits for a route to
// fall quiet, which a route that fails on every run may never do.
const abandonedStreamAge = 10 * time.Minute

// ReviewReplicationStream previews a route without retiring its generation.
// Admission repeats the comparison under the pipeline lock.
func (s *Store) ReviewReplicationStream(ctx context.Context, desired filament.ReplicationStream) (*continuity.Review, error) {
	current, err := activeStream(ctx, s.q, desired)
	if err != nil || current.ID == "" {
		return nil, err
	}
	return continuity.Evaluate(current, desired), nil
}

func activeStream(ctx context.Context, q *sqlcgen.Queries, desired filament.ReplicationStream) (filament.ReplicationStream, error) {
	row, err := q.GetActiveReplicationStream(ctx, sqlcgen.GetActiveReplicationStreamParams{TenantID: string(desired.Tenant), PipelineID: desired.PipelineID, RouteKey: desired.Route})
	if errors.Is(err, pgx.ErrNoRows) {
		return filament.ReplicationStream{}, nil
	}
	if err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: load active replication stream: %w", err)
	}
	return replicationStreamFromRow(row)
}

// ResolveReplicationStream reuses a compatible stream that is not abandoned.
// It replaces an abandoned one, and the reviewed generation after explicit
// confirmation, by retiring it and creating the caller-supplied stream as the
// next generation atomically.
func (s *Store) ResolveReplicationStream(ctx context.Context, desired filament.ReplicationStream) (filament.ReplicationStream, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: begin replication stream resolution: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	stream, err := resolveReplicationStream(ctx, s.q.WithTx(tx), desired)
	if err != nil {
		return filament.ReplicationStream{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: commit replication stream resolution: %w", err)
	}
	return stream, nil
}

// resolveReplicationStream resolves a stream using the caller's transaction.
// Run admission uses this helper so retiring a predecessor and inserting the
// run either both commit or both roll back.
func resolveReplicationStream(ctx context.Context, q *sqlcgen.Queries, desired filament.ReplicationStream) (filament.ReplicationStream, error) {
	if desired.ID == "" || desired.Tenant == "" || desired.PipelineID == "" || desired.Route == "" ||
		desired.SourceConnectionID == "" || desired.SinkConnectionID == "" || desired.ConsumerName == "" ||
		desired.ContinuityFingerprint == "" || desired.CreatedFromPipelineVersionID == "" {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: resolve replication stream: required identity is missing")
	}
	consumerConfigValue := desired.ConsumerConfig
	if consumerConfigValue == nil {
		consumerConfigValue = map[string]any{}
	}
	consumerConfig, err := json.Marshal(consumerConfigValue)
	if err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: marshal replication consumer config: %w", err)
	}
	if _, err := q.LockPipelineForReplicationStream(ctx, sqlcgen.LockPipelineForReplicationStreamParams{
		PipelineID: desired.PipelineID, TenantID: string(desired.Tenant),
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return filament.ReplicationStream{}, fmt.Errorf("resolve replication stream for pipeline %q: %w", desired.PipelineID, filament.ErrNotFound)
		}
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: lock replication stream route: %w", err)
	}

	current, err := activeStream(ctx, q, desired)
	if err != nil {
		return filament.ReplicationStream{}, err
	}
	if current.ID != "" {
		review := continuity.Evaluate(current, desired)
		if review == nil {
			// An abandoned stream is held by no run, so it is replaced without
			// a review. A checkpoint save locks the stream and not the
			// pipeline, so lock the stream too: a position saved before the
			// check keeps the stream, and one saved after finds it retired.
			if _, err := q.LockReplicationStream(ctx, sqlcgen.LockReplicationStreamParams{
				ReplicationStreamID: current.ID, TenantID: string(desired.Tenant),
			}); err != nil {
				return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: lock replication stream: %w", err)
			}
			abandoned, err := q.ReplicationStreamAbandoned(ctx, sqlcgen.ReplicationStreamAbandonedParams{
				ReplicationStreamID: current.ID, AgeUs: abandonedStreamAge.Microseconds(),
			})
			if err != nil {
				return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: inspect replication stream progress: %w", err)
			}
			if !abandoned {
				if current.ContinuityFingerprint != desired.ContinuityFingerprint {
					if err := q.UpgradeStreamFingerprint(ctx, sqlcgen.UpgradeStreamFingerprintParams{TenantID: string(desired.Tenant), StreamID: current.ID, Fingerprint: desired.ContinuityFingerprint}); err != nil {
						return filament.ReplicationStream{}, err
					}
					current.ContinuityFingerprint = desired.ContinuityFingerprint
				}
				return current, nil
			}
		} else {
			if desired.NewGenerationToken != review.Token {
				return filament.ReplicationStream{}, review
			}
			live, err := q.StreamHasLiveRun(ctx, sqlcgen.StreamHasLiveRunParams{StreamID: current.ID, TenantID: string(desired.Tenant)})
			if err != nil {
				return filament.ReplicationStream{}, err
			}
			if live {
				return filament.ReplicationStream{}, fmt.Errorf("%w: stop the current stream before starting a new generation", filament.ErrRunOverlap)
			}
		}
		if err := q.RetireReplicationStream(ctx, current.ID); err != nil {
			return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: retire replication stream: %w", err)
		}
	}
	generation, err := q.NextReplicationStreamGeneration(ctx, sqlcgen.NextReplicationStreamGenerationParams{
		PipelineID: desired.PipelineID, RouteKey: desired.Route,
	})
	if err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: choose replication stream generation: %w", err)
	}
	row, err := q.CreateReplicationStream(ctx, sqlcgen.CreateReplicationStreamParams{
		ReplicationStreamID: desired.ID, TenantID: string(desired.Tenant), PipelineID: desired.PipelineID,
		RouteKey: desired.Route, Generation: generation, SourceConnectionID: desired.SourceConnectionID,
		SinkConnectionID: desired.SinkConnectionID, ConsumerName: desired.ConsumerName,
		ConsumerConfig: consumerConfig, ContinuityFingerprint: desired.ContinuityFingerprint,
		CreatedFromPipelineVersionID: desired.CreatedFromPipelineVersionID,
	})
	if err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: create replication stream: %w", err)
	}
	stream, err := replicationStreamFromRow(row)
	if err != nil {
		return filament.ReplicationStream{}, err
	}
	return stream, nil
}

// LoadReplicationStream returns one stream generation by ID.
func (s *Store) LoadReplicationStream(ctx context.Context, id string) (filament.ReplicationStream, error) {
	row, err := s.q.GetReplicationStream(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return filament.ReplicationStream{}, fmt.Errorf("load replication stream %q: %w", id, filament.ErrNotFound)
		}
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: load replication stream: %w", err)
	}
	return replicationStreamFromRow(row)
}

// ListRetiredReplicationStreams returns predecessor generations still eligible
// for connector-side cleanup.
func (s *Store) ListRetiredReplicationStreams(ctx context.Context, pipelineID, route string) ([]filament.ReplicationStream, error) {
	rows, err := s.q.ListRetiredReplicationStreamsForRoute(ctx, sqlcgen.ListRetiredReplicationStreamsForRouteParams{
		PipelineID: pipelineID, RouteKey: route,
	})
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: list retired replication streams: %w", err)
	}
	return replicationStreamsFromRows(rows)
}

// MarkReplicationStreamCleaned removes a retired generation from subsequent
// connector cleanup scans while preserving its audit row.
func (s *Store) MarkReplicationStreamCleaned(ctx context.Context, id string) error {
	if err := s.q.MarkReplicationStreamCleaned(ctx, id); err != nil {
		return fmt.Errorf("datastore/postgres: mark replication stream %q cleaned: %w", id, err)
	}
	return nil
}

var (
	_ filament.ReplicationStreamReleaseStore = (*Store)(nil)
	_ filament.RunReapEvidenceStore          = (*Store)(nil)
)

// SetRunReapedUnproven records whether the reaper failed the run without proof
// that its worker stopped.
func (s *Store) SetRunReapedUnproven(ctx context.Context, tenant filament.TenantID, run filament.RunID, unproven bool) error {
	if err := s.q.SetRunReapedUnproven(ctx, sqlcgen.SetRunReapedUnprovenParams{
		ReapedUnproven: unproven, TenantID: string(tenant), RunID: string(run),
	}); err != nil {
		return fmt.Errorf("datastore/postgres: record reap evidence: %w", err)
	}
	return nil
}

// RetireReleasableReplicationStreams retires the streams no run can continue
// from. Each candidate is checked again under the pipeline lock run admission
// takes, so a run admitted meanwhile keeps its stream.
func (s *Store) RetireReleasableReplicationStreams(ctx context.Context, filter filament.ReplicationStreamReleaseFilter) (int, error) {
	params := sqlcgen.ListReleasableReplicationStreamsParams{
		TenantID:           toText(string(filter.Tenant)),
		SourceConnectionID: toText(filter.SourceConnectionID),
		QuietUs:            filter.Quiet.Microseconds(),
	}
	candidates, err := s.q.ListReleasableReplicationStreams(ctx, params)
	if err != nil {
		return 0, fmt.Errorf("datastore/postgres: list releasable replication streams: %w", err)
	}
	retired := 0
	var failures []error
	for _, candidate := range candidates {
		params.ReplicationStreamID = toText(candidate.ID)
		ok, err := s.retireReleasable(ctx, candidate, params)
		if err != nil {
			failures = append(failures, fmt.Errorf("datastore/postgres: retire replication stream %q: %w", candidate.ID, err))
			continue
		}
		if ok {
			retired++
		}
	}
	return retired, errors.Join(failures...)
}

func (s *Store) retireReleasable(ctx context.Context, candidate *sqlcgen.ListReleasableReplicationStreamsRow, params sqlcgen.ListReleasableReplicationStreamsParams) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if _, err := q.LockPipelineForReplicationStreamRelease(ctx, sqlcgen.LockPipelineForReplicationStreamReleaseParams{
		PipelineID: candidate.PipelineID, TenantID: candidate.TenantID,
	}); err != nil {
		return false, err
	}
	// A checkpoint save locks the stream, not the pipeline. Locking the stream
	// before the check below keeps a stream whose position was just saved.
	if _, err := q.LockReplicationStream(ctx, sqlcgen.LockReplicationStreamParams{
		ReplicationStreamID: candidate.ID, TenantID: candidate.TenantID,
	}); errors.Is(err, pgx.ErrNoRows) {
		return false, nil // retired since it was listed
	} else if err != nil {
		return false, err
	}
	still, err := q.ListReleasableReplicationStreams(ctx, params)
	if err != nil || len(still) == 0 {
		return false, err
	}
	if err := q.RetireReplicationStream(ctx, candidate.ID); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ListUnreleasedReplicationStreams returns retired streams that no run is
// using and whose consumer has not been released.
func (s *Store) ListUnreleasedReplicationStreams(ctx context.Context, filter filament.ReplicationStreamReleaseFilter) ([]filament.ReplicationStream, error) {
	rows, err := s.q.ListUnreleasedReplicationStreams(ctx, sqlcgen.ListUnreleasedReplicationStreamsParams{
		TenantID: toText(string(filter.Tenant)), SourceConnectionID: toText(filter.SourceConnectionID),
	})
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: list unreleased replication streams: %w", err)
	}
	return replicationStreamsFromRows(rows)
}

// ListConnectionReplicationStreams returns every stream on a source
// connection whose consumer has not been released.
func (s *Store) ListConnectionReplicationStreams(ctx context.Context, tenant filament.TenantID, connectionID string) ([]filament.ReplicationStream, error) {
	rows, err := s.q.ListConnectionReplicationStreams(ctx, sqlcgen.ListConnectionReplicationStreamsParams{
		TenantID: string(tenant), SourceConnectionID: connectionID,
	})
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: list connection replication streams: %w", err)
	}
	return replicationStreamsFromRows(rows)
}

// ReconcileReplicationStreamResources records the complete desired membership
// of a stream. New and re-added names are pending; omitted names are retired.
func (s *Store) ReconcileReplicationStreamResources(ctx context.Context, streamID string, tenant filament.TenantID, resources []string, bootstrapMode string) ([]filament.ReplicationStreamResource, error) {
	if streamID == "" || tenant == "" || strings.TrimSpace(bootstrapMode) == "" {
		return nil, fmt.Errorf("datastore/postgres: reconcile replication stream resources: required identity is missing")
	}
	names := append([]string(nil), resources...)
	slices.Sort(names)
	names = slices.Compact(names)
	for _, name := range names {
		if strings.TrimSpace(name) == "" {
			return nil, fmt.Errorf("datastore/postgres: reconcile replication stream resources: resource name is empty")
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: begin replication resource reconciliation: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	if _, err := q.LockReplicationStream(ctx, sqlcgen.LockReplicationStreamParams{
		ReplicationStreamID: streamID, TenantID: string(tenant),
	}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("reconcile replication stream %q: %w", streamID, filament.ErrNotFound)
		}
		return nil, fmt.Errorf("datastore/postgres: lock replication stream: %w", err)
	}
	rows, err := reconcileStreamMembership(ctx, q, streamID, tenant, names, bootstrapMode, nil)
	if err != nil {
		return nil, err
	}
	out, err := replicationStreamResourcesFromRows(rows)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("datastore/postgres: commit replication resource reconciliation: %w", err)
	}
	return out, nil
}

// reconcileStreamMembership applies the desired membership under the caller's
// stream lock: unknown and retired names become pending, names left out are
// retired, and active names in reset go back to pending so they are read from
// the beginning again. Names that were retired or are in reset lose the
// progress of an earlier baseline and the sink evidence certified with it. Any
// change moves the membership revision.
func reconcileStreamMembership(ctx context.Context, q *sqlcgen.Queries, streamID string, tenant filament.TenantID, names []string, bootstrapMode string, reset []string) ([]*sqlcgen.ReplicationStreamResource, error) {
	before, err := q.ListReplicationStreamResources(ctx, streamID)
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: list replication resources before reconciliation: %w", err)
	}
	for _, name := range names {
		if err := q.UpsertReplicationStreamResource(ctx, sqlcgen.UpsertReplicationStreamResourceParams{
			ReplicationStreamID: streamID, TenantID: string(tenant), ResourceName: name,
			BootstrapMode: bootstrapMode, BootstrapConfig: []byte(`{}`),
		}); err != nil {
			return nil, fmt.Errorf("datastore/postgres: reconcile replication resource %q: %w", name, err)
		}
	}
	if err := q.RetireReplicationStreamResources(ctx, sqlcgen.RetireReplicationStreamResourcesParams{
		ReplicationStreamID: streamID, ResourceNames: names,
	}); err != nil {
		return nil, fmt.Errorf("datastore/postgres: retire removed replication resources: %w", err)
	}
	if len(reset) > 0 {
		if _, err := q.ResetStreamMembers(ctx, sqlcgen.ResetStreamMembersParams{StreamID: streamID, TenantID: string(tenant), ResourceNames: reset}); err != nil {
			return nil, fmt.Errorf("datastore/postgres: reset replication resources: %w", err)
		}
	}
	restarted := slices.Clone(reset)
	for _, r := range before {
		if r.Status == int16(filament.ReplicationStreamResourceRetired) && slices.Contains(names, r.ResourceName) {
			restarted = append(restarted, r.ResourceName)
		}
	}
	if err := dropBaselineCursors(ctx, q, streamID, tenant, restarted); err != nil {
		return nil, fmt.Errorf("datastore/postgres: drop baseline progress: %w", err)
	}
	// A restarted resource's first epoch may empty its destination, depending
	// on the sink and the write policy. The store cannot tell, so it drops the
	// evidence certified before the restart, erring toward a duplicate on
	// replay rather than a skipped row.
	if len(restarted) > 0 {
		if err := q.DropLatestStreamEvidence(ctx, sqlcgen.DropLatestStreamEvidenceParams{StreamID: streamID, TenantID: string(tenant), ResourceNames: restarted}); err != nil {
			return nil, fmt.Errorf("datastore/postgres: drop sink evidence: %w", err)
		}
	}
	rows, err := q.ListReplicationStreamResources(ctx, streamID)
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: list reconciled replication resources: %w", err)
	}
	if !sameReplicationStreamMembership(before, rows) {
		if err := q.BumpReplicationStreamMembershipRevision(ctx, sqlcgen.BumpReplicationStreamMembershipRevisionParams{
			ReplicationStreamID: streamID, TenantID: string(tenant),
		}); err != nil {
			return nil, fmt.Errorf("datastore/postgres: bump replication membership revision: %w", err)
		}
	}
	return rows, nil
}

// dropBaselineCursors removes the baseline progress of names from the stream's
// committed positions, so their next baseline starts over.
func dropBaselineCursors(ctx context.Context, q *sqlcgen.Queries, streamID string, tenant filament.TenantID, names []string) error {
	if len(names) == 0 {
		return nil
	}
	positions, err := latestPositions(ctx, q, &sqlcgen.ReplicationStream{ID: streamID, TenantID: string(tenant)})
	if err != nil {
		return err
	}
	if !streamkit.DropBaselineCursors(positions, names) {
		return nil
	}
	data, err := json.Marshal(positions)
	if err != nil {
		return err
	}
	return q.ReplaceLatestStreamPositions(ctx, sqlcgen.ReplaceLatestStreamPositionsParams{StreamID: streamID, TenantID: string(tenant), Positions: data})
}

func sameReplicationStreamMembership(a, b []*sqlcgen.ReplicationStreamResource) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ReplicationStreamID != b[i].ReplicationStreamID ||
			a[i].TenantID != b[i].TenantID ||
			a[i].ResourceName != b[i].ResourceName ||
			a[i].Status != b[i].Status ||
			a[i].BootstrapMode != b[i].BootstrapMode ||
			!bytes.Equal(a[i].BootstrapConfig, b[i].BootstrapConfig) ||
			a[i].SchemaFingerprint != b[i].SchemaFingerprint {
			return false
		}
	}
	return true
}

// ListReplicationStreamResources returns current and historical resource
// membership for one stream, sorted by resource name.
func (s *Store) ListReplicationStreamResources(ctx context.Context, streamID string) ([]filament.ReplicationStreamResource, error) {
	if _, err := s.q.GetReplicationStream(ctx, streamID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("list replication stream %q resources: %w", streamID, filament.ErrNotFound)
		}
		return nil, fmt.Errorf("datastore/postgres: load replication stream: %w", err)
	}
	rows, err := s.q.ListReplicationStreamResources(ctx, streamID)
	if err != nil {
		return nil, fmt.Errorf("datastore/postgres: list replication stream resources: %w", err)
	}
	return replicationStreamResourcesFromRows(rows)
}

func replicationStreamFromRow(row *sqlcgen.ReplicationStream) (filament.ReplicationStream, error) {
	var consumerConfig map[string]any
	if err := json.Unmarshal(row.ConsumerConfig, &consumerConfig); err != nil {
		return filament.ReplicationStream{}, fmt.Errorf("datastore/postgres: unmarshal replication consumer config: %w", err)
	}
	return filament.ReplicationStream{
		ID: row.ID, Tenant: filament.TenantID(row.TenantID), PipelineID: row.PipelineID,
		Route: row.RouteKey, Generation: row.Generation, SourceConnectionID: row.SourceConnectionID,
		SinkConnectionID: row.SinkConnectionID, ConsumerName: row.ConsumerName,
		ConsumerConfig: consumerConfig, ContinuityFingerprint: row.ContinuityFingerprint,
		Status: filament.ReplicationStreamStatus(row.Status), CreatedFromPipelineVersionID: row.CreatedFromPipelineVersionID,
		Error: row.Error.String, RetiredAt: fromTimestamptz(row.RetiredAt),
		CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
	}, nil
}

func replicationStreamsFromRows(rows []*sqlcgen.ReplicationStream) ([]filament.ReplicationStream, error) {
	out := make([]filament.ReplicationStream, 0, len(rows))
	for _, row := range rows {
		stream, err := replicationStreamFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, stream)
	}
	return out, nil
}

func replicationStreamResourcesFromRows(rows []*sqlcgen.ReplicationStreamResource) ([]filament.ReplicationStreamResource, error) {
	out := make([]filament.ReplicationStreamResource, 0, len(rows))
	for _, row := range rows {
		var bootstrapConfig map[string]any
		if err := json.Unmarshal(row.BootstrapConfig, &bootstrapConfig); err != nil {
			return nil, fmt.Errorf("datastore/postgres: unmarshal replication bootstrap config: %w", err)
		}
		out = append(out, filament.ReplicationStreamResource{
			ID: row.ID, ReplicationStreamID: row.ReplicationStreamID, Tenant: filament.TenantID(row.TenantID),
			Resource: row.ResourceName, Status: filament.ReplicationStreamResourceStatus(row.Status),
			BootstrapMode: row.BootstrapMode, BootstrapConfig: bootstrapConfig,
			SchemaFingerprint: row.SchemaFingerprint.String, BootstrapRun: filament.RunID(row.BootstrapRunID.String),
			BootstrapStartedAt: fromTimestamptz(row.BootstrapStartedAt), ActivatedAt: fromTimestamptz(row.ActivatedAt),
			RetiredAt: fromTimestamptz(row.RetiredAt), Error: row.Error.String,
			CreatedAt: row.CreatedAt.Time, UpdatedAt: row.UpdatedAt.Time,
		})
	}
	return out, nil
}
