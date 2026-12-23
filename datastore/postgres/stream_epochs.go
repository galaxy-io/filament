package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/postgres/sqlcgen"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

var _ filament.StreamRuntimeStore = (*Store)(nil)

// CommitEpoch atomically stores immutable certificate bytes and domain progress.
// Identical retries return historical success before checking current authority;
// they never renew a lease. New commits require a bound pipeline completion and
// a live owner, current membership, sequential epoch, and comparable progress.
func (s *Store) CommitEpoch(ctx context.Context, request filament.EpochCommit) (filament.CommittedEpoch, error) {
	data, err := request.Certificate.CanonicalBytes(s.codecs)
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	var cert filament.EpochCertificate
	if err := json.Unmarshal(data, &cert); err != nil {
		return filament.CommittedEpoch{}, err
	}
	if len(cert.Coverage.Claims) != 0 {
		return filament.CommittedEpoch{}, filament.ErrIncompleteCoverage
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	lease := filament.LeaseToken{Tenant: cert.Tenant, Attempt: cert.Ref.Attempt}
	stream, err := lockRuntime(ctx, q, requestOf(lease))
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	old, err := q.GetStreamEpoch(ctx, sqlcgen.GetStreamEpochParams{StreamID: stream.ID, TenantID: stream.TenantID, Epoch: cert.Ref.Epoch})
	if err == nil {
		if !bytes.Equal(old.Certificate, data) {
			return filament.CommittedEpoch{}, filament.ErrEpochConflict
		}
		return committedFromRow(old)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return filament.CommittedEpoch{}, err
	}
	if stream.Status != 0 {
		return filament.CommittedEpoch{}, filament.ErrFenced
	}
	if err := request.ValidateCompletion(s.codecs); err != nil {
		return filament.CommittedEpoch{}, err
	}
	activation, err := q.GetStreamExecution(ctx, sqlcgen.GetStreamExecutionParams{StreamID: stream.ID, TenantID: stream.TenantID})
	if err != nil {
		return filament.CommittedEpoch{}, runtimeError(err)
	}
	if activation.PipelineVersionID != cert.PipelineVersionID || activation.LastEpoch == math.MaxInt64 || cert.Ref.Epoch != activation.LastEpoch+1 {
		return filament.CommittedEpoch{}, filament.ErrEpochConflict
	}
	if err := validateEpochMembership(ctx, q, stream, activation, cert); err != nil {
		return filament.CommittedEpoch{}, err
	}
	if err := validateEpochMessageSchemas(ctx, q, stream, activation, cert); err != nil {
		return filament.CommittedEpoch{}, err
	}
	snapshot, err := s.validateProgress(ctx, q, stream, activation, cert.Coverage.Positions)
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	if err := currentAttempt(ctx, q, stream, lease, true); err != nil {
		return filament.CommittedEpoch{}, err
	}
	positions, err := json.Marshal(snapshot)
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	evidence, err := evidenceSnapshot(ctx, q, stream, activation, cert.Receipts)
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	row, err := insertEpoch(ctx, q, stream, cert, data, positions, evidence)
	if err != nil {
		return filament.CommittedEpoch{}, err
	}
	if err := saveEpochConformance(ctx, q, lease, request.Completion.Conformed()); err != nil {
		return filament.CommittedEpoch{}, err
	}
	if err := advanceEpoch(ctx, q, sqlcgen.AdvanceStreamEpochParams{StreamID: stream.ID, TenantID: stream.TenantID, Epoch: cert.Ref.Epoch, PreviousEpoch: activation.LastEpoch}); err != nil {
		return filament.CommittedEpoch{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return filament.CommittedEpoch{}, err
	}
	return filament.CommittedEpoch{Certificate: cert, CommittedAt: row.CommittedAt.Time}, nil
}

func advanceEpoch(ctx context.Context, q *sqlcgen.Queries, params sqlcgen.AdvanceStreamEpochParams) error {
	n, err := q.AdvanceStreamEpoch(ctx, params)
	if err != nil {
		return err
	}
	if n != 1 {
		return filament.ErrEpochConflict
	}
	return nil
}

// The receipt rows are already locked and advanced by insertEpoch. Historical
// retries return before either update, including retries after a lost reply.
func saveEpochConformance(ctx context.Context, q *sqlcgen.Queries, lease filament.LeaseToken, counts map[string][]filament.ConformedValues) error {
	if len(counts) == 0 {
		return nil
	}
	rows, err := q.ListResources(ctx, sqlcgen.ListResourcesParams{TenantID: string(lease.Tenant), RunID: string(lease.Attempt.RunID)})
	if err != nil {
		return err
	}
	for _, row := range rows {
		changes := counts[row.ResourceName]
		if len(changes) == 0 {
			continue
		}
		prior, err := filament.DecodeConformed(row.Conformance)
		if err != nil {
			return err
		}
		state := filament.ResourceState{Tenant: lease.Tenant, Run: lease.Attempt.RunID, Resource: row.ResourceName, Records: row.Records, Bytes: row.Bytes, Status: filament.RunStatus(row.Status), Error: row.Error, Conformed: prior}
		for _, a := range changes {
			state.AddConformed(a.Column, a.Rule, a.Action, a.Values, a.Repeated)
		}
		if err := upsertResource(ctx, q, state); err != nil {
			return err
		}
		delete(counts, row.ResourceName)
	}
	if len(counts) != 0 {
		return filament.ErrIncompleteCoverage
	}
	return nil
}

// evidenceSnapshot applies the certificate's receipt evidence to the snapshot
// stored with the previous epoch and encodes the result for the new epoch row.
func evidenceSnapshot(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, activation *sqlcgen.GetStreamExecutionRow, receipts []filament.EpochReceipt) ([]byte, error) {
	var previous map[string]filament.ReceiptEvidence
	if activation.LastEpoch > 0 {
		var err error
		previous, err = latestEvidence(ctx, q, stream)
		if err != nil {
			return nil, err
		}
	}
	return json.Marshal(filament.MergeEvidence(previous, receipts))
}

// insertEpoch records the certificate, adds its totals to the run, and folds
// its per-resource receipts into the run's resource rows, all in one
// transaction so the counts never disagree.
func insertEpoch(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, cert filament.EpochCertificate, data, positions, evidence []byte) (*sqlcgen.CreateStreamEpochRow, error) {
	row, err := q.CreateStreamEpoch(ctx, sqlcgen.CreateStreamEpochParams{
		StreamID: stream.ID, TenantID: stream.TenantID,
		Epoch: cert.Ref.Epoch, AttemptToken: cert.Ref.Attempt.Token,
		Certificate: data, Positions: positions, Evidence: evidence,
		RunID: string(cert.Ref.Attempt.RunID), Records: cert.Records, Bytes: cert.Bytes,
	})
	if err != nil {
		return nil, err
	}
	for _, receipt := range cert.Receipts {
		if err := q.AddResourceProgress(ctx, sqlcgen.AddResourceProgressParams{
			RunID: string(cert.Ref.Attempt.RunID), ResourceName: receipt.Resource, TenantID: stream.TenantID,
			Status:  int16(filament.RunRunning), //nolint:gosec // small enum
			Records: receipt.Rows, Bytes: receipt.Bytes,
		}); err != nil {
			return nil, err
		}
	}
	return row, nil
}

// validateEpochMembership fences an epoch certified under stale membership,
// then admits the members whose baseline it carries before checking that
// every resource it names is a member.
func validateEpochMembership(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, activation *sqlcgen.GetStreamExecutionRow, cert filament.EpochCertificate) error {
	if cert.Ref.MembershipRevision != stream.MembershipRevision {
		return filament.ErrMembershipChanged
	}
	if err := activateEpochMembers(ctx, q, stream, cert.Coverage.Activated); err != nil {
		return err
	}
	return validateEpochResources(ctx, q, stream, activation, cert)
}

// activateEpochMembers admits the pending members whose baseline this epoch
// certifies. Their activation moves the membership revision, which the owner
// reloads before binding its next epoch.
func activateEpochMembers(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, activated []string) error {
	if len(activated) == 0 {
		return nil
	}
	n, err := q.ActivateStreamMembers(ctx, sqlcgen.ActivateStreamMembersParams{StreamID: stream.ID, TenantID: stream.TenantID, ResourceNames: activated})
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	return q.BumpReplicationStreamMembershipRevision(ctx, sqlcgen.BumpReplicationStreamMembershipRevisionParams{ReplicationStreamID: stream.ID, TenantID: stream.TenantID})
}

func validateEpochResources(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, activation *sqlcgen.GetStreamExecutionRow, cert filament.EpochCertificate) error {
	rows, err := q.ListReplicationStreamResources(ctx, stream.ID)
	if err != nil {
		return err
	}
	active := make(map[string]bool, len(rows))
	member := make(map[string]bool, len(rows))
	for _, r := range rows {
		status := filament.ReplicationStreamResourceStatus(r.Status)
		active[r.ResourceName] = status == filament.ReplicationStreamResourceActive
		member[r.ResourceName] = status == filament.ReplicationStreamResourceActive || baselining(status)
	}
	var spec filament.RunSpec
	if err := json.Unmarshal(activation.RunSpec, &spec); err != nil {
		return err
	}
	// A baseline can span epochs, so a member still waiting on one may carry
	// rows before the epoch that activates it. Retired and failed resources
	// may not.
	for _, resource := range spec.Resources {
		if !member[resource] {
			return filament.ErrMembershipChanged
		}
	}
	for _, r := range cert.Receipts {
		if !member[r.Resource] {
			return filament.ErrMembershipChanged
		}
	}
	for resource := range cert.MessageSchemas {
		if !active[resource] {
			return filament.ErrMembershipChanged
		}
	}
	return nil
}

// baselining reports whether a member has yet to complete its baseline.
func baselining(status filament.ReplicationStreamResourceStatus) bool {
	return status == filament.ReplicationStreamResourcePending || status == filament.ReplicationStreamResourceBootstrapping
}

func validateEpochMessageSchemas(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, activation *sqlcgen.GetStreamExecutionRow, cert filament.EpochCertificate) error {
	if activation.LastEpoch == 0 {
		return nil
	}
	row, err := q.GetStreamEpoch(ctx, sqlcgen.GetStreamEpochParams{StreamID: stream.ID, TenantID: stream.TenantID, Epoch: activation.LastEpoch})
	if err != nil {
		return err
	}
	previous, err := committedFromRow(row)
	if err != nil {
		return err
	}
	if err := previous.Certificate.ValidateMessageSchemas(); err != nil {
		return err
	}
	if (previous.Certificate.MessageSchemas == nil) != (cert.MessageSchemas == nil) {
		return filament.ErrEpochConflict
	}
	if cert.MessageSchemas != nil && previous.Certificate.PipelineVersionID != cert.PipelineVersionID {
		return filament.ErrEpochConflict
	}
	return schema.CheckMessageLayouts(previous.Certificate.MessageSchemas, cert.MessageSchemas)
}

// validateProgress checks the new coverage against the last snapshot and returns
// the merged snapshot to store with the new epoch. Domains not covered by this
// epoch keep their previous position.
func (s *Store) validateProgress(ctx context.Context, q *sqlcgen.Queries, stream *sqlcgen.ReplicationStream, activation *sqlcgen.GetStreamExecutionRow, positions filament.DomainPositions) (filament.DomainPositions, error) {
	snapshot := make(filament.DomainPositions)
	if activation.LastEpoch > 0 {
		previous, err := latestPositions(ctx, q, stream)
		if err != nil {
			return nil, err
		}
		snapshot = previous
	}
	byDomain := make(map[string]filament.DomainKey, len(snapshot))
	for d := range snapshot {
		byDomain[d.Domain] = d
	}
	seen := make(map[string]bool, len(positions))
	for d, p := range positions {
		if seen[d.Domain] {
			return nil, filament.ErrPositionIncomparable
		}
		seen[d.Domain] = true
		oldKey, ok := byDomain[d.Domain]
		if ok {
			order, err := rowmodel.ComparePositions(s.codecs, oldKey, snapshot[oldKey], d, p)
			if err != nil {
				return nil, err
			}
			switch order {
			case rowmodel.PositionEqual, rowmodel.PositionBefore:
			case rowmodel.PositionAfter:
				return nil, filament.ErrPositionRegression
			default:
				return nil, filament.ErrPositionIncomparable
			}
			delete(snapshot, oldKey)
		}
		snapshot[d] = p
	}
	return snapshot, nil
}

// GetEpoch resolves a historical commit by tenant and generation without checking
// live lease authority. A recovered certificate is not permission to acknowledge.
func (s *Store) GetEpoch(ctx context.Context, req filament.EpochLookup) (filament.CommittedEpoch, error) {
	if req.Tenant == "" || req.Key.Epoch <= 0 {
		return filament.CommittedEpoch{}, filament.ErrNotFound
	}
	_, err := s.q.GetReplicationStreamPipelineID(ctx, sqlcgen.GetReplicationStreamPipelineIDParams{StreamID: req.Key.StreamID, TenantID: string(req.Tenant), Generation: req.Key.Generation})
	if err != nil {
		return filament.CommittedEpoch{}, runtimeError(err)
	}
	row, err := s.q.GetStreamEpoch(ctx, sqlcgen.GetStreamEpochParams{StreamID: req.Key.StreamID, TenantID: string(req.Tenant), Epoch: req.Key.Epoch})
	if err != nil {
		return filament.CommittedEpoch{}, runtimeError(err)
	}
	return committedFromRow(row)
}

func committedFromRow(row *sqlcgen.StreamEpoch) (filament.CommittedEpoch, error) {
	var cert filament.EpochCertificate
	if err := json.Unmarshal(row.Certificate, &cert); err != nil {
		return filament.CommittedEpoch{}, err
	}
	return filament.CommittedEpoch{Certificate: cert, CommittedAt: row.CommittedAt.Time}, nil
}
