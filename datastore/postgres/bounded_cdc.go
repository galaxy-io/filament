package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
)

var _ filament.BoundedCDCStore = (*Store)(nil)

// ClaimBoundedAttempt reserves and claims in one transaction. No supervisor
// dispatches these attempts, so there must never be an unclaimed lease.
func (s *Store) ClaimBoundedAttempt(ctx context.Context, req filament.StreamStateRequest, run filament.RunID, ttl time.Duration) (filament.Attempt, error) {
	if !validTTL(ttl) || ttl%time.Microsecond != 0 {
		return filament.Attempt{}, errors.New("invalid bounded attempt TTL")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return filament.Attempt{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	stream, err := lockRuntime(ctx, q, req)
	if err != nil {
		return filament.Attempt{}, err
	}
	if stream.Status != 0 || stream.CurrentRunID.String != string(run) || stream.DesiredState != string(filament.StreamEnabled) {
		return filament.Attempt{}, filament.ErrFenced
	}
	seq, err := q.LockDrainRequest(ctx, sqlcgen.LockDrainRequestParams{TenantID: stream.TenantID, RunID: string(run), RequestedStatus: int16(filament.RunRequested)})
	if errors.Is(err, pgx.ErrNoRows) {
		return filament.Attempt{}, filament.ErrFenced
	}
	if err != nil {
		return filament.Attempt{}, err
	}
	// A short drain can finish before the tracker even folds run.started.
	// Only a resume or a failed start publication permits another claim.
	prefix := fmt.Sprintf("%s/%d/", run, seq)
	previous, err := q.GetLatestRouteAttempt(ctx, sqlcgen.GetLatestRouteAttemptParams{PipelineID: stream.PipelineID, Route: stream.RouteKey, TenantID: stream.TenantID})
	if err == nil && !filament.AttemptTermination(previous.Termination.String).AllowsTakeover() {
		return filament.Attempt{}, filament.ErrTakeoverBlocked
	}
	if err == nil && strings.HasPrefix(previous.ExecutionID, prefix) && previous.Reason != filament.AttemptReasonStartFailed {
		return filament.Attempt{}, filament.ErrFenced
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return filament.Attempt{}, err
	}
	if s.worker != nil {
		prefix += "worker/"
	}
	row, err := q.CreateStreamAttempt(ctx, sqlcgen.CreateStreamAttemptParams{StreamID: stream.ID, TenantID: stream.TenantID, ExecutionID: prefix + uuid.NewString(), DesiredRevision: stream.DesiredRevision, TtlUs: ttl.Microseconds()})
	if err != nil {
		return filament.Attempt{}, err
	}
	a, err := attemptFromRow(row, stream)
	if err != nil {
		return filament.Attempt{}, err
	}
	if !a.Spec.Options.DrainToHead || a.Spec.Options.Execution.Normalize() != filament.ExecutionBounded || a.Spec.Run != run {
		return filament.Attempt{}, filament.ErrFenced
	}
	n, err := q.ClaimStreamAttempt(ctx, sqlcgen.ClaimStreamAttemptParams{Token: row.Token, TenantID: stream.TenantID, ExecutionID: row.ExecutionID, RunID: stream.CurrentRunID})
	if err != nil {
		return filament.Attempt{}, err
	}
	if n != 1 {
		return filament.Attempt{}, filament.ErrFenced
	}
	if s.worker != nil {
		if err := s.worker.command("SELECT pg_advisory_lock($1::bigint)", -row.Token); err != nil {
			return filament.Attempt{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		if s.worker != nil {
			s.worker.release(row.Token)
		}
		return filament.Attempt{}, err
	}
	a.Claimed = true
	return a, nil
}
