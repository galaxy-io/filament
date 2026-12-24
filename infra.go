package filament

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/rowmodel"
)

// RunProgressStore saves a batch fold and its bus high-water mark in the
// same transaction. A duplicate sequence leaves the stored run untouched.
type RunProgressStore interface {
	SaveRunProgress(ctx context.Context, run RunState, seq uint64) error
}

// DataStore persists run, resource, checkpoint, and dedup state — the
// control plane's system of record.
type DataStore interface {
	Ping(ctx context.Context) error // reachability, for readiness probes
	EnsureTenant(ctx context.Context, id TenantID, name string) error
	// ResolveTenant maps a provider's organization id onto filament's tenant
	// id, minting the row on first sight and refreshing the display name.
	ResolveTenant(ctx context.Context, externalID, name string) (TenantID, error)
	// EnsureUser creates the user row for a provider subject within a tenant,
	// or touches it when it exists, and returns filament's id for it.
	EnsureUser(ctx context.Context, tenant TenantID, externalID string) (UserID, error)

	SaveRun(ctx context.Context, s RunState) error
	// CreateRun persists a new run row or promotes a pre-created RunScheduled
	// row. A row that has progressed past RunScheduled is left untouched and
	// ErrVersionConflict returned, so a racing intake cannot roll a live run
	// back to an earlier status.
	CreateRun(ctx context.Context, s RunState) error
	LoadRun(ctx context.Context, tenant TenantID, id RunID) (RunState, error)
	// ListRuns returns the page selected by the filter's Limit/Offset plus the
	// total number of runs matching the filter before the page was cut.
	ListRuns(ctx context.Context, f RunFilter) ([]RunState, int, error)
	// DeleteRun removes a run and its resources. Only the scheduler calls it, to
	// reap pre-created RunScheduled rows; deleting a run that ever executed would
	// discard history. Deleting a missing run is a no-op.
	DeleteRun(ctx context.Context, tenant TenantID, id RunID) error

	UpsertResource(ctx context.Context, rs ResourceState) error // enabled toggle + progress
	ListResources(ctx context.Context, tenant TenantID, id RunID) ([]ResourceState, error)

	SaveCheckpoint(ctx context.Context, tenant TenantID, id RunID, cp Checkpoint) error
	LoadCheckpoint(ctx context.Context, tenant TenantID, id RunID, resource string) (Checkpoint, error)
	SaveResourceCheckpoint(ctx context.Context, tenant TenantID, state ResourceCheckpointState) error
	LoadResourceCheckpoint(ctx context.Context, tenant TenantID, key ResourceCheckpointKey) (ResourceCheckpointState, error)
	ListResourceCheckpoints(ctx context.Context, tenant TenantID, route ResourceCheckpointRoute) ([]ResourceCheckpointState, error)
	DeleteResourceCheckpoint(ctx context.Context, tenant TenantID, key ResourceCheckpointKey) error

	DedupSeen(ctx context.Context, tenant string, run RunID, seq uint64) (bool, error)
	// DedupHighWater reads the highest seq applied for (tenant, run) without
	// advancing it. ok is false when no fact for the run has been recorded yet.
	DedupHighWater(ctx context.Context, tenant string, run RunID) (seq uint64, ok bool, err error)

	CreateConnection(ctx context.Context, c Connection) (Connection, error)
	UpdateConnection(ctx context.Context, c Connection) (Connection, error)
	LoadConnection(ctx context.Context, tenant TenantID, id string) (Connection, error)
	ListConnections(ctx context.Context, f ConnectionFilter) ([]Connection, int, error)
	DeleteConnection(ctx context.Context, tenant TenantID, id string) error

	CreatePipeline(ctx context.Context, p *ingestionv1.Pipeline) (*ingestionv1.Pipeline, error)
	CreatePipelineVersion(ctx context.Context, tenant TenantID, pipelineID string, v *ingestionv1.PipelineVersion) (*ingestionv1.PipelineVersion, error)
	UpdatePipeline(ctx context.Context, p *ingestionv1.Pipeline) (*ingestionv1.Pipeline, error)
	// LoadPipeline includes soft-deleted pipelines; check DeletedAt before
	// mutating or running one.
	LoadPipeline(ctx context.Context, tenant TenantID, id string) (*ingestionv1.Pipeline, error)
	LoadPipelineVersion(ctx context.Context, tenant TenantID, pipelineID string, version int64) (*ingestionv1.PipelineVersion, error)
	ListPipelineVersions(ctx context.Context, f PipelineVersionFilter) ([]*ingestionv1.PipelineVersion, int, error)
	ListPipelines(ctx context.Context, f PipelineFilter) ([]*ingestionv1.Pipeline, int, error)
	DeletePipeline(ctx context.Context, tenant TenantID, id string) error

	// Notifier writes run in a transaction that checks the pipeline still
	// exists and is not deleted. Updates and deletes of a missing or deleted
	// rule return ErrNotFound; the last write wins.

	// CreateNotifier adds a pipeline notification rule.
	CreateNotifier(ctx context.Context, n *ingestionv1.Notifier) (*ingestionv1.Notifier, error)
	// LoadNotifier includes deleted rules. Check DeletedAt before using one.
	LoadNotifier(ctx context.Context, tenant TenantID, pipelineID, id string) (*ingestionv1.Notifier, error)
	// ListNotifiers returns matching rules ordered by ID.
	ListNotifiers(ctx context.Context, tenant TenantID, pipelineID string, includeDeleted bool) ([]*ingestionv1.Notifier, error)
	// UpdateNotifier replaces a rule's settings. Its ID, tenant, pipeline, and
	// type cannot change. Clean up replaced secrets only after success.
	UpdateNotifier(ctx context.Context, n *ingestionv1.Notifier) (*ingestionv1.Notifier, error)
	// DeleteNotifier marks a rule deleted and returns it, including secret
	// references for cleanup.
	DeleteNotifier(ctx context.Context, tenant TenantID, pipelineID, id string) (*ingestionv1.Notifier, error)

	Name() string
}

// ReplicationStreamStore is the optional durable stream capability used by CDC
// and event-stream routes. It is separate from DataStore so lightweight stores
// do not need to model external consumer lifecycles.
type ReplicationStreamStore interface {
	LoadReplicationStream(ctx context.Context, id string) (ReplicationStream, error)
	ListRetiredReplicationStreams(ctx context.Context, pipelineID, route string) ([]ReplicationStream, error)
	MarkReplicationStreamCleaned(ctx context.Context, id string) error
	ReconcileReplicationStreamResources(ctx context.Context, streamID string, tenant TenantID, resources []string, bootstrapMode string) ([]ReplicationStreamResource, error)
	ListReplicationStreamResources(ctx context.Context, streamID string) ([]ReplicationStreamResource, error)
}

// ErrStreamRetired means a position was offered to a retired replication
// stream, which takes none. Offering it again cannot succeed.
var ErrStreamRetired = errors.New("replication stream is retired")

// ReplicationStreamReleaseStore is the optional capability behind releasing
// source-side consumers outside a run, such as the slot a failed first run
// leaves behind. A stream is retired before its consumer is released, so a
// later run takes a new consumer name and never shares the one being dropped.
type ReplicationStreamReleaseStore interface {
	// RetireReleasableReplicationStreams retires the active bounded streams no
	// run can continue from, and reports how many. These are the streams of a
	// deleted pipeline or source connection and those with no saved position.
	// A filter naming a connection covers every idle stream on it instead.
	RetireReleasableReplicationStreams(ctx context.Context, filter ReplicationStreamReleaseFilter) (int, error)
	// ListUnreleasedReplicationStreams returns the retired streams that no run
	// is using and whose consumer is still on the source.
	ListUnreleasedReplicationStreams(ctx context.Context, filter ReplicationStreamReleaseFilter) ([]ReplicationStream, error)
	// ListConnectionReplicationStreams returns every stream on a source
	// connection whose consumer has not been released, in use or not.
	ListConnectionReplicationStreams(ctx context.Context, tenant TenantID, connectionID string) ([]ReplicationStream, error)
	MarkReplicationStreamCleaned(ctx context.Context, id string) error
}

// RunReapEvidenceStore records which failed runs the reaper failed without
// proof that their worker stopped. Such a worker may still commit, so the
// stream release sweep keeps the run's replication stream until the run
// reports its own outcome or its pipeline or source connection is deleted.
type RunReapEvidenceStore interface {
	SetRunReapedUnproven(ctx context.Context, tenant TenantID, run RunID, unproven bool) error
}

// ReplicationStreamReleaseFilter narrows a release pass. The zero value covers
// every tenant.
type ReplicationStreamReleaseFilter struct {
	// Tenant and SourceConnectionID are set together, for a connection that is
	// being deleted.
	Tenant             TenantID
	SourceConnectionID string
	// Quiet leaves a stream active while one of its runs changed this
	// recently, so a worker that is still winding down can finish.
	Quiet time.Duration
}

// ReplicationStreamRunStore admits a run and resolves its desired replication
// stream in one transaction. Keeping this separate from CreateRun prevents a
// compile or a rejected overlapping run from retiring the stream that an
// existing run still owns.
type ReplicationStreamRunStore interface {
	CreateRunWithReplicationStream(ctx context.Context, state RunState, desired ReplicationStream) error
}

// RunTransitionStore applies lifecycle commands with a compare-and-swap on
// the current status. The tracker calls it when it folds a pause, resume, or
// cancel command fact, because a resume clears first-write-wins stamps that
// SaveRun keeps. It is separate from DataStore so adapters can reject run
// signaling explicitly instead of emulating it with LoadRun and SaveRun.
type RunTransitionStore interface {
	TransitionRun(
		ctx context.Context,
		tenant TenantID,
		id RunID,
		from []RunStatus,
		to RunStatus,
		opts RunTransitionOptions,
	) (RunState, error)
}

// RunTransitionOptions controls the attempt-local state reset performed by a
// lifecycle transition. Ended stamps ended_at (first-write-wins) at transition
// time. Set it only on transitions into terminal states, so the row carries an
// end time before the outcome fact is folded.
type RunTransitionOptions struct {
	ResetExecution   bool
	PreserveProgress bool
	Ended            bool
	// CommandSeq is the bus stream sequence of a resume command, persisted on
	// the run row so redelivery after a tracker restart still recognizes it.
	CommandSeq uint64
}

// ResourceCheckpointKey identifies durable progress shared by runs of one
// immutable pipeline route. Resource is deliberately part of the key so each
// table advances independently.
type ResourceCheckpointKey struct {
	PipelineID        string
	PipelineVersionID string
	Route             string
	Resource          string
	// ReplicationStreamID replaces pipeline-version identity for durable stream
	// checkpoints. It is empty for version-scoped incremental checkpoints.
	ReplicationStreamID string
}

// ResourceCheckpointRoute identifies every resource cursor one pipeline
// version keeps for one source-to-sink route.
type ResourceCheckpointRoute struct {
	PipelineID        string
	PipelineVersionID string
	Route             string
	// ReplicationStreamID selects the active resources of one durable stream.
	// It is empty for version-scoped incremental checkpoint listings.
	ReplicationStreamID string
}

// ResourceCheckpointState is the durable cursor plus its most recent writer.
// Connector-specific phases and cursor shapes remain opaque inside Checkpoint.
type ResourceCheckpointState struct {
	Key        ResourceCheckpointKey
	Run        RunID
	Checkpoint Checkpoint
	UpdatedAt  time.Time
}

// ReplicationStreamStatus is the lifecycle of one independently advancing
// source consumer. An active pipeline route has exactly one active generation.
type ReplicationStreamStatus int16

const (
	// ReplicationStreamActive indicates that the stream is advancing normally.
	// Its ordinal is persisted; map it explicitly if exposed by protobuf.
	ReplicationStreamActive ReplicationStreamStatus = iota
	// ReplicationStreamRetired indicates that the stream no longer participates in replication.
	ReplicationStreamRetired
	// ReplicationStreamError indicates that the stream cannot currently advance.
	ReplicationStreamError
)

// ReplicationStream is the continuity identity shared by compatible versions
// of one pipeline route. ConsumerName is connector-specific: a PostgreSQL slot,
// Kafka consumer group, or NATS durable consumer.
type ReplicationStream struct {
	ID                    string
	Tenant                TenantID
	PipelineID            string
	Route                 string
	Generation            int64
	SourceConnectionID    string
	SinkConnectionID      string
	ConsumerName          string
	ConsumerConfig        map[string]any
	ContinuityFingerprint string
	// Admission-only evidence. Neither value is persisted in a run request.
	LegacyFingerprint            string `json:"-"`
	NewGenerationToken           string `json:"-"`
	Status                       ReplicationStreamStatus
	CreatedFromPipelineVersionID string
	Error                        string
	RetiredAt                    *time.Time
	CreatedAt                    time.Time
	UpdatedAt                    time.Time
}

// ReplicationStreamResourceStatus records whether one table/topic is waiting
// for bootstrap, participating in the stream, or retired from its retention
// floor. Checkpoint presence is deliberately separate from membership.
type ReplicationStreamResourceStatus int16

const (
	// ReplicationStreamResourcePending indicates that the resource is waiting to bootstrap.
	// Its ordinal is persisted; map it explicitly if exposed by protobuf.
	ReplicationStreamResourcePending ReplicationStreamResourceStatus = iota
	// ReplicationStreamResourceBootstrapping indicates that the resource is being bootstrapped.
	ReplicationStreamResourceBootstrapping
	// ReplicationStreamResourceActive indicates that the resource participates in the stream.
	ReplicationStreamResourceActive
	// ReplicationStreamResourceRetired indicates that the resource no longer participates in the stream.
	ReplicationStreamResourceRetired
	// ReplicationStreamResourceError indicates that the resource could not join or advance with the stream.
	ReplicationStreamResourceError
)

// ReplicationStreamResource is one resource's membership and bootstrap state
// within a replication stream.
type ReplicationStreamResource struct {
	ID                  string
	ReplicationStreamID string
	Tenant              TenantID
	Resource            string
	Status              ReplicationStreamResourceStatus
	BootstrapMode       string
	BootstrapConfig     map[string]any
	SchemaFingerprint   string
	BootstrapRun        RunID
	BootstrapStartedAt  *time.Time
	ActivatedAt         *time.Time
	RetiredAt           *time.Time
	Error               string
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// ConnectorKind identifies which registry owns a reusable connection.
type ConnectorKind int

// Connector kinds identify which registry owns a reusable connection.
const (
	ConnectorKindUnspecified ConnectorKind = iota
	ConnectorKindSource
	ConnectorKindSink
)

// Connection is the persistence-domain representation of reusable connector config.
// Config contains no plaintext fields declared as FieldSecret.
type Connection struct {
	ID         string
	Tenant     string
	Kind       ConnectorKind
	Name       string
	Connector  string
	Config     map[string]any
	SecretRefs map[string]string
	Version    int64
	CreatedAt  int64
	UpdatedAt  int64
	// DeletedAt is unix milliseconds, zero when the connection is live.
	DeletedAt       int64
	CreatedByUserID string
	UpdatedByUserID string
	DeletedByUserID string
}

// ConnectionFilter narrows a connection listing by tenant and/or kind.
type ConnectionFilter struct {
	Tenant         string
	Kind           ConnectorKind
	IncludeDeleted bool
	ListOptions
}

// PipelineFilter narrows a pipeline listing by tenant.
type PipelineFilter struct {
	Tenant         string
	IncludeDeleted bool
	ListOptions
}

// PipelineVersionFilter narrows a pipeline version listing.
type PipelineVersionFilter struct {
	Tenant     TenantID
	PipelineID string
	ListOptions
}

// ListOptions controls search, deterministic ordering, and offset pagination
// for datastore-backed collection RPCs.
type ListOptions struct {
	Search         string
	SortBy         string
	SortDescending bool
	Limit          int
	Offset         int
}

// ErrVersionConflict indicates an optimistic-lock mismatch.
var ErrVersionConflict = errors.New("version conflict")

// ErrRunOverlap means another requested, running, or paused run already owns
// the same replication route.
var ErrRunOverlap = errors.New("run overlaps an active replication route")

// ScheduleLeaseTTL bounds how long a ClaimDue lease is honored before a
// schedule is eligible to be reclaimed.
const ScheduleLeaseTTL = 5 * time.Minute

// ScheduleStore persists schedules and hands out due ones under a claim, so
// concurrent schedulers never double-fire.
type ScheduleStore interface {
	SaveSchedule(ctx context.Context, s ScheduleState) error
	LoadSchedule(ctx context.Context, tenant TenantID, id ScheduleID) (ScheduleState, error)
	LoadPipelineSchedule(ctx context.Context, tenant TenantID, pipelineID string) (ScheduleState, error)
	ListSchedules(ctx context.Context, f ScheduleFilter) ([]ScheduleState, error)
	DeleteSchedule(ctx context.Context, tenant TenantID, id ScheduleID) error
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]ScheduleState, error) // SELECT … FOR UPDATE SKIP LOCKED
	ReleaseScheduleClaim(ctx context.Context, tenant TenantID, id ScheduleID) error
}

// PipelineScheduleStore atomically creates a pipeline and its optional primary
// schedule.
type PipelineScheduleStore interface {
	ScheduleStore
	CreatePipelineWithSchedule(ctx context.Context, p *ingestionv1.Pipeline, schedule *ScheduleState) (*ingestionv1.Pipeline, error)
}

// UsageDataStore is an optional DataStore capability (see PipelineScheduleStore)
// behind the anonymous usage report. It reads only, apart from the install row.
type UsageDataStore interface {
	// LoadUsageInstall returns the install's random ID and when it was made,
	// creating the row on first use.
	LoadUsageInstall(ctx context.Context) (UsageInstall, error)
	// CountUsage reads what the install holds now and what ended or was
	// created in [start, end).
	CountUsage(ctx context.Context, start, end time.Time) (UsageCounts, error)
}

// UsageInstall is the install row.
type UsageInstall struct {
	ID        string
	CreatedAt time.Time
}

// UsageCounts is what the usage report is built from.
type UsageCounts struct {
	Tenants            int64
	Members            int64
	Connections        []UsageConnection
	Pipelines          []UsagePipeline
	Notifiers          map[string]int64
	WebhookEndpoints   int64
	PipelinesCreated   int64
	ConnectionsCreated int64
	Runs               []UsageRuns
	Records            int64
	Bytes              int64
}

// UsageConnection is one connection. Deleted ones are kept so runs that
// ended still name their connectors.
type UsageConnection struct {
	ID        string
	Kind      string
	Connector string
	Deleted   bool
}

// UsagePipeline is one live pipeline and its current graph.
type UsagePipeline struct {
	Continuous bool
	Scheduled  bool
	Graph      *ingestionv1.PipelineGraph
}

// UsageRuns counts runs of one pipeline version that ended in one status.
// Graph is empty for runs without a pipeline version.
type UsageRuns struct {
	Status    RunStatus
	Scheduled bool
	Graph     *ingestionv1.PipelineGraph
	Count     int64
}

// MetricsStore is an optional DataStore capability (see PipelineScheduleStore)
// for run metrics queries, backing metrics.v1.MetricsService. Ping mirrors
// DataStore's (readiness probes); a backend that needs cleanup on shutdown
// additionally implements io.Closer (checked optionally, same as DataStore
// backends — see cmd/server/main.go).
type MetricsStore interface {
	Ping(ctx context.Context) error
	QueryRunTimeseries(ctx context.Context, q RunTimeseriesQuery) ([]RunTimeseries, error)
	QueryRunAggregate(ctx context.Context, q RunAggregateQuery) ([]RunAggregateRow, error)
}

// ScheduleSpec defines when a pipeline runs and whether occurrences may overlap.
type ScheduleSpec struct {
	Tenant     TenantID
	Name       string
	PipelineID string
	Cron       string
	Timezone   string
	Overlap    OverlapPolicy
	Enabled    bool
}

// OverlapPolicy decides what a tick does when the previous run is still
// in flight.
type OverlapPolicy int

// The supported overlap policies.
const (
	OverlapSkip  OverlapPolicy = iota
	OverlapAllow               // run concurrently
)

// ScheduleState is a persisted schedule plus derived timing.
type ScheduleState struct {
	ID        ScheduleID
	Spec      ScheduleSpec
	Enabled   bool
	LastFired *time.Time
	NextFire  *time.Time
	CreatedAt time.Time
}

// ScheduleFilter narrows a schedule listing; zero fields match everything.
type ScheduleFilter struct {
	Tenant  TenantID
	Enabled *bool
	Limit   int
	Cursor  string
}

// Secrets resolves opaque references to secret material, keeping plaintext
// out of configs and stores.
type Secrets interface {
	Read(ctx context.Context, ref string) (Secret, error)
	Write(ctx context.Context, ref string, s Secret) error
	Delete(ctx context.Context, ref string) error
	Name() string
}

// Secret is plaintext, in-memory only; never logged, never on the bus.
type Secret struct {
	Tenant TenantID
	Value  []byte
	Meta   map[string]string
}

// SecretRotator replaces the value of an existing secret without creating a
// secret or changing its reference. Rotation must not recreate a deleted secret.
// Implementations preserve tenant isolation and encrypt values at rest.
type SecretRotator interface {
	RotateSecret(ctx context.Context, ref string, secret Secret) error
}

// ConnectionSecretPrefix namespaces the secret refs the connection API mints on
// a tenant's behalf: filament/<tenant>/<connID>/<field>/v<version>/<attempt>.
const ConnectionSecretPrefix = "filament/"

// ConnectionSecretRef builds the canonical ref for a connection-managed secret.
func ConnectionSecretRef(tenant, connID, field string, version int64) string {
	return fmt.Sprintf("%s%s/%s/%s/v%d", ConnectionSecretPrefix, tenant, connID, field, version)
}

// ValidateConnectionSecretRef enforces the sole cross-tenant isolation rule for
// the shared, ref-keyed secret store: a ref in the connection-managed namespace
// (filament/<tenant>/...) may only be read or written by its owning tenant.
// Refs outside that namespace (e.g. env-style) carry no tenant and pass through.
func ValidateConnectionSecretRef(ref string, tenant TenantID) error {
	if !strings.HasPrefix(ref, ConnectionSecretPrefix) {
		return nil
	}
	owner, _, ok := strings.Cut(ref[len(ConnectionSecretPrefix):], "/")
	if !ok || owner == "" {
		return fmt.Errorf("malformed connection secret ref %q", ref)
	}
	if owner != string(tenant) {
		return fmt.Errorf("secret ref %q is not owned by tenant %q", ref, tenant)
	}
	return nil
}

// Dispatcher routes a resolved RunSpec to whatever executes it.
type Dispatcher interface {
	Dispatch(ctx context.Context, spec RunSpec) (RunHandle, error) // bus | inline | binary | k8s
	Name() string
}

// Runtime executes runs and delivers lifecycle signals to them.
type Runtime interface {
	Run(ctx context.Context, spec RunSpec) (RunHandle, error)
	Signal(ctx context.Context, h RunHandle, sig Signal) error
	Name() string
}

// RunHandle is a caller's grip on a dispatched run: poll its status or block
// for the result.
type RunHandle interface {
	ID() RunID
	Status(ctx context.Context) (RunStatus, error)
	Wait(ctx context.Context) (RunResult, error)
}

// Signal is a lifecycle command sent to a running run.
type Signal int

// The run signals.
const (
	SignalPause Signal = iota
	SignalResume
	SignalCancel
)

type (
	// SourceFactory constructs a fresh Source instance per resolve.
	SourceFactory func() Source
	// SinkFactory constructs a fresh Sink instance per resolve.
	SinkFactory func() Sink
)

// SourceRegistry maps source names to factories and exposes their specs for
// the catalog.
type SourceRegistry interface {
	Register(name string, f SourceFactory)
	Resolve(name string) (Source, error)
	Spec(name string) (ConnectorSpec, error)
	Specs() []ConnectorSpec
}

// SinkRegistry maps sink names to factories and exposes their specs for the
// catalog.
type SinkRegistry interface {
	Register(name string, f SinkFactory)
	Resolve(name string) (Sink, error)
	Spec(name string) (SinkSpec, error)
	Specs() []SinkSpec
}

// mapConfig is the concrete Config backing a connector's Ref.Config (a decoded
// map[string]any from YAML/JSON). It reads tolerantly across the numeric forms
// JSON round-trips produce. Secret resolution is not wired here yet — Secret and
// SecretRef return the raw value, so a secrets provider can be layered in later.
type mapConfig map[string]any

// NewConfig adapts a decoded map into a Config. A nil map yields an empty Config
// where every lookup misses (Has → false, scalars → zero).
func NewConfig(m map[string]any) Config { return mapConfig(m) }

var _ Config = mapConfig(nil)

func (c mapConfig) Has(key string) bool {
	_, ok := c[key]
	return ok
}

func (c mapConfig) String(key string) string {
	if s, ok := c[key].(string); ok {
		return s
	}
	return ""
}

// Int tolerates the int / int64 / float64 forms a decoder may produce.
func (c mapConfig) Int(key string) int {
	switch n := c[key].(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func (c mapConfig) Bool(key string) bool {
	b, _ := c[key].(bool)
	return b
}

// Duration parses a string value with time.ParseDuration, or treats a numeric
// value as a count of seconds.
func (c mapConfig) Duration(key string) time.Duration {
	switch v := c[key].(type) {
	case string:
		d, err := time.ParseDuration(v)
		if err != nil {
			return 0
		}
		return d
	case int:
		return time.Duration(v) * time.Second
	case int64:
		return time.Duration(v) * time.Second
	case float64:
		return time.Duration(v) * time.Second
	default:
		return 0
	}
}

// Secret returns the raw configured value. Resolution against a Secrets provider
// is layered on by the engine once that wiring lands; until then a config may
// carry an inline value for dev.
func (c mapConfig) Secret(key string) string { return c.String(key) }

// SecretRef returns the reference string a Secrets provider would resolve.
func (c mapConfig) SecretRef(key string) string { return c.String(key) }

// Raw returns the underlying decoded map for callers that need to iterate keys
// (e.g. passing arbitrary backend properties through to a connector library).
func (c mapConfig) Raw() map[string]any { return c }

// Sub returns a nested Config, or an empty one if the key is absent or not a map.
func (c mapConfig) Sub(key string) Config {
	if m, ok := c[key].(map[string]any); ok {
		return mapConfig(m)
	}
	return mapConfig(nil)
}

// RecordSink is where a Source pushes extracted rows — the engine's inlet, not a
// data Sink. A source opens one RowWriter per (resource, part) it reads and
// appends rows into it; the pipeline turns the writer's flushes into Batches.
type RecordSink = arrowbatch.Inlet

// RowWriter is a typed, columnar row appender for one (resource, part). A row is
// written by calling one Append method per schema field, in schema order, then
// EndRow; the first append opens the row and EndRow closes it. Each Append must
// match the field's Arrow type as mapped by arrowbatch.Schema: Bool, Int16, Int32,
// Int64, Float32, Float64, Decimal (Precision > 0), String (string, json, uuid,
// array, unknown, unbounded decimal), Bytes, Date (days since epoch), Time
// (microseconds since midnight), Timestamp (microseconds since epoch, UTC for
// timestamptz). Null is valid for any field.
//
// A writer belongs to the one goroutine that appends to it. It flushes on its own
// when a chunk is full and, at the next EndRow, when the pipeline's flush timer
// has asked; a source whose stream goes idle calls Flush itself so buffered rows
// do not wait for the next one. Drain flushes and then marks the part complete.
type RowWriter = arrowbatch.RowWriter

// RowMeta is what a row carries beside its columns: its operation and the resume
// metadata the pipeline turns into the batch's checkpoint delta.
type RowMeta = rowmodel.Meta

// Config is typed, tolerant read access to a connector's configuration; every
// accessor misses to a zero value.
type Config interface {
	String(key string) string
	Int(key string) int
	Bool(key string) bool
	Duration(key string) time.Duration
	Secret(key string) string
	SecretRef(key string) string
	Sub(key string) Config
	Has(key string) bool
	Raw() map[string]any
}

// Checkpoint is a resource's resumable cursor: keyed reads plus an immutable
// Set that returns an updated copy. CheckpointData is the concrete form.
type Checkpoint = rowmodel.Checkpoint

// Logger is structured leveled logging with field accumulation via With.
type Logger interface {
	Trace(msg string, kv ...Field)
	Debug(msg string, kv ...Field)
	Info(msg string, kv ...Field)
	Warn(msg string, kv ...Field)
	Error(msg string, err error, kv ...Field)
	With(kv ...Field) Logger
}

// Tracer starts spans; the returned context carries the span for nesting.
type Tracer interface {
	Start(ctx context.Context, name string) (context.Context, Span)
}

// ── Observability primitives ────────────────────────────────────────────────

// Field is a structured log field.
type Field struct {
	Key   string
	Value any
}

// Span is one traced operation; End it exactly once.
type Span interface {
	End()
	SetError(err error)
	SetAttr(key string, v any)
}

// Domain identifiers. TenantID and RunID double as subject tokens, so they
// carry Valid methods.
type (
	// TenantID identifies a tenant.
	TenantID string
	// UserID identifies a user row filament owns; providers map their own
	// subject onto it through the tenant-scoped external id.
	UserID string
	// RunID identifies a run.
	RunID string
	// ScheduleID identifies a schedule.
	ScheduleID string
)

// DefaultTenantID identifies the built-in tenant used when callers omit one.
const DefaultTenantID TenantID = "00000000-0000-0000-0000-000000000000"

// Valid reports whether the ID is usable as a subject token (see ValidToken).
// TenantID and RunID become subject tokens, so they must validate before a run
// is accepted or an event published.
func (t TenantID) Valid() error { return ValidToken(string(t)) }

// Valid reports whether the run ID is usable as a subject token (see ValidToken).
func (r RunID) Valid() error { return ValidToken(string(r)) }

// ValidToken reports whether s is usable as a single subject token, wrapping
// [ErrInvalidToken] on the first problem. See [eventbus.ValidToken].
func ValidToken(s string) error { return eventbus.ValidToken(s) }

// IsValidToken is the boolean form of ValidToken.
func IsValidToken(s string) bool { return eventbus.IsValidToken(s) }

var (
	// ErrInvalidToken is returned when an ID (tenant/run/…) can't be used as a
	// subject token. Aliased to the shared sentinel so errors.Is matches across
	// the eventbus boundary.
	ErrInvalidToken = eventbus.ErrInvalidToken

	// ErrNotFound is the sentinel a DataStore returns (wrapped) when a run,
	// resource, or checkpoint does not exist, so callers can branch with
	// errors.Is — e.g. the tracker creating run state on first sight of a fact.
	ErrNotFound = errors.New("not found")
)

// Ref names a connector (source or sink) together with its config
// — the indirection a RunRequest carries instead of live instances.
type Ref struct {
	Connector string
	ConfigRef string
	Config    map[string]any

	// SecretRefs maps a connector config field to a Secrets reference.
	SecretRefs map[string]string
}
