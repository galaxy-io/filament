package filament

import (
	"context"
	"errors"
	"time"
)

// StreamRuntimeStore is an optional engine extension, not part of DataStore or
// connector lifecycles. PostgreSQL implements it on Store with explicitly configured codecs.
// All operations are tenant-scoped. StartAttempt, renewal and certification must
// serialize authority. Tokens increase across generations. Identical certificate
// retries return historical success without granting current ack authority.
// New epoch commits require sealed pipeline completion, in addition to source
// coverage and destination durability receipts. Historical retries grant no authority.
type StreamRuntimeStore interface {
	ActivateStream(context.Context, StreamActivation) (StreamState, error)
	StartAttempt(context.Context, StartAttemptRequest) (Attempt, error)
	RenewLease(context.Context, LeaseToken, time.Duration) error
	EndAttempt(context.Context, EndAttemptRequest) error
	LoadStreamState(context.Context, StreamStateRequest) (StreamState, error)
	ListReconcileCandidates(context.Context, ReconcileQuery) (ReconcilePage, error)
	SetDesiredState(context.Context, DesiredStateChange) error
	CommitEpoch(context.Context, EpochCommit) (CommittedEpoch, error)
	GetEpoch(context.Context, EpochLookup) (CommittedEpoch, error)
}

// StreamResourceErrorStore persists resource health under current worker authority.
// An empty message clears an earlier startup failure without resetting progress.
type StreamResourceErrorStore interface {
	SetStreamResourceError(context.Context, LeaseToken, string, string) error
}

// StreamDesiredState records intended execution independently of worker health.
type StreamDesiredState string

// Desired stream states guide whether a supervisor should admit further attempts.
const (
	StreamEnabled StreamDesiredState = "enabled"
	StreamPaused  StreamDesiredState = "paused"
	StreamStopped StreamDesiredState = "stopped"
)

// StreamStateRequest identifies a tenant-scoped stream generation.
type StreamStateRequest struct {
	Tenant TenantID
	Stream StreamRef
}

// LeaseToken binds complete attempt ownership to its tenant.
type LeaseToken struct {
	Tenant  TenantID
	Attempt AttemptRef
}

// StartAttemptRequest supplies immutable execution identity and expected state for admission.
// DispatchVersion records the release the supervisor dispatched the attempt with.
type StartAttemptRequest struct {
	Tenant                                TenantID
	Stream                                StreamRef
	Run                                   RunID
	ExecutionID, PipelineVersionID, Route string
	DispatchVersion                       string
	ExpectedRevision                      int64
	TTL                                   time.Duration
}

// StreamActivation initializes immutable execution for an already admitted run.
// Compatible execution revisions are a later compiler feature; initialization is
// idempotent only for the same specification. The spec must not contain attempt identity.
type StreamActivation struct {
	StreamStateRequest
	Spec RunSpec
}

// Attempt describes one admitted worker lifetime and its lease interval.
type Attempt struct {
	// Claimed records that a worker began executing this attempt.
	Claimed bool
	// YieldRequested asks the worker to end cleanly after its current epoch so a
	// successor can take over. The stream's desired state is unchanged.
	YieldRequested       bool
	DispatchVersion      string
	Spec                 RunSpec
	Revision             int64
	Termination          AttemptTermination
	Reason               string
	Lease                LeaseToken
	StartedAt, ExpiresAt time.Time
	EndedAt              *time.Time
}

// AttemptTermination describes how a worker ended. Clean is the worker's own
// record of a closed session. Unproven is its record that closure failed.
// Reaped is the supervisor's record that the worker is gone: its lease lapsed
// and whatever ran it confirmed it stopped. An expired lease alone proves
// nothing.
type AttemptTermination string

// Termination outcomes distinguish proven closure from unproven shutdown.
const (
	AttemptClean    AttemptTermination = "clean"
	AttemptReaped   AttemptTermination = "reaped"
	AttemptUnproven AttemptTermination = "unproven"
)

// AllowsTakeover reports whether a successor may start after this attempt.
func (t AttemptTermination) AllowsTakeover() bool {
	return t == AttemptClean || t == AttemptReaped
}

// AttemptReasonUpgrade is the clean end reason of an attempt that yielded to a
// successor on a newer release. The supervisor restarts it without backoff.
const AttemptReasonUpgrade = "yielded for upgrade"

// AttemptReasonShutdown is the clean end reason of an attempt whose worker was
// asked to stop, as when its pod is evicted. The supervisor restarts it without
// backoff.
const AttemptReasonShutdown = "worker shut down"

// AttemptReasonStartFailed means run.started was never published and
// the worker performed no extraction. The same trigger can retry.
const AttemptReasonStartFailed = "start publication failed"

// AttemptReasonWorkerLost is the reason of a reaped attempt whose worker never
// reported how it ended.
const AttemptReasonWorkerLost = "worker lost"

// EndAttemptRequest conditionally records termination under the owning lease.
type EndAttemptRequest struct {
	Lease       LeaseToken
	Termination AttemptTermination
	Reason      string
}

// StreamState provides authoritative intent and recovery state for a stream generation.
type StreamState struct {
	StreamStateRequest
	Desired                  StreamDesiredState
	Revision                 int64
	PipelineVersionID, Route string
	Run                      RunID
	Attempt                  *Attempt
	CommittedPositions       DomainPositions
	// CommittedEvidence is the latest certified receipt evidence of each source
	// resource, kept with CommittedPositions. A resource without evidence is absent.
	CommittedEvidence  map[string]ReceiptEvidence
	LastEpoch          *EpochKey
	MembershipRevision int64
	Membership         map[string]ReplicationStreamResourceStatus
}

// ReconcileQuery selects a bounded page of tenant-scoped reconciliation candidates.
type ReconcileQuery struct {
	Tenant TenantID
	After  string
	Limit  int
}

// ReconcilePage returns stream states and an opaque continuation cursor.
type ReconcilePage struct {
	States []StreamState
	Next   string
}

// DesiredStateChange requests an intent update guarded by the expected revision.
type DesiredStateChange struct {
	StreamStateRequest
	ExpectedRevision int64
	Desired          StreamDesiredState
}

// EpochLookup identifies a historical certificate within its tenant scope.
type EpochLookup struct {
	Tenant TenantID
	Key    EpochKey
}

// ErrTakeoverBlocked reports that predecessor quiescence has not been proven.
var ErrTakeoverBlocked = errors.New("stream: takeover blocked")

// ContinuousRunStore adds durable run admission and dispatch to the epoch store.
// Implementations serialize claims and ownership independently of connector type.
type ContinuousRunStore interface {
	DataStore
	StreamRuntimeStore
	ReplicationStreamRunStore
	ClaimStreamAttempt(context.Context, LeaseToken) error
	RetireUnclaimedAttempt(context.Context, LeaseToken) error
	// YieldAttempt marks the live attempt holding the lease. An attempt that
	// already ended is left as it is.
	YieldAttempt(context.Context, LeaseToken) error
	// ReapAttempt records that the worker of a claimed attempt is gone, which
	// lets a successor start. The caller holds the proof. The attempt must not
	// have ended clean and its lease must have expired, or the call returns
	// ErrTakeoverBlocked.
	ReapAttempt(context.Context, LeaseToken) error
	PendingStreamRuns(context.Context, string, int) ([]RunState, error)
	StreamProgress(context.Context, TenantID, RunID) (int64, int64, time.Time, error)
}

// StreamStateRequest identifies the admitted stream for this run.
func (s RunState) StreamStateRequest() (StreamStateRequest, error) {
	if s.Request.ReplicationStream == nil {
		return StreamStateRequest{}, errors.New("continuous run has no stream identity")
	}
	return StreamStateRequest{Tenant: s.Tenant, Stream: *s.Request.ReplicationStream}, nil
}

// BoundedCDCStore admits a single worker for a bounded run. The worker
// claims its own attempt because bounded dispatch carries only a run ID.
type BoundedCDCStore interface {
	ContinuousRunStore
	ClaimBoundedAttempt(context.Context, StreamStateRequest, RunID, time.Duration) (Attempt, error)
}
