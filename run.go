package filament

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/galaxy-io/filament/schema"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// RunSpec is the fully resolved execution plan for one run — what a Runtime
// receives after the engine has bound refs, ingestion type, and options.
type RunSpec struct {
	// LegacyCDCPosition preserves the starting position until the first epoch commits.
	// Deprecated(legacy-cdc): Remove after checkpoint migration.
	LegacyCDCPosition string `json:",omitempty"`
	// StreamAttempt is authoritative for continuous execution. Existing dispatch
	// fields, when populated, must agree with the admitted attempt.
	StreamAttempt *AttemptRef `json:",omitempty"`
	Tenant        TenantID
	Run           RunID
	// StartedAt is the logical run's first start time. A zero value is stamped by
	// the runner; resumed executions retain the original value.
	StartedAt time.Time
	// SinkWriteID identifies a finite destination write without changing the logical run.
	// It is set locally by the runner when opening a continuous sink session.
	SinkWriteID        RunID     `json:"-"`
	SinkWriteStartedAt time.Time `json:"-"`
	// ResumeWriteID identifies the write of a run resumed after a pause that
	// committed rows, and is empty otherwise. Those rows are already published
	// under the run ID, so a sink that names its objects after the run uses this
	// ID for the rest. Every resume has its own.
	ResumeWriteID RunID `json:"-"`
	// ExecutionID identifies one dispatch attempt of a logical run. Dispatchers
	// derive it from the run.requested fact so redelivery is idempotent while a
	// later resume creates fresh worker infrastructure.
	ExecutionID        string
	PipelineID         string
	PipelineVersionID  string
	SourceConnectionID string
	SinkConnectionID   string
	CheckpointRoute    string
	ReplicationStream  *StreamRef
	CursorConfigs      map[string]ResourceCursorConfig
	// Columns narrows each resource to the listed source columns; an absent
	// resource reads every column.
	Columns map[string][]string
	// Partitions narrows the partitions each resource backfills; an absent
	// resource backfills every partition.
	Partitions map[string][]string
	// SinkConfigs holds each resource's resource-scoped sink config; an absent
	// resource uses the sink's defaults.
	SinkConfigs map[string]map[string]any
	// Resync names resources read from the beginning again by this run.
	Resync        []string
	Source        Ref
	Sink          Ref
	Resources     []string
	Selectors     []string
	SchemaReviews map[string]schema.Review `json:",omitempty"`
	PendingTables []string                 `json:",omitempty"`
	// IngestionTypes maps each resource to its ingestion type; the "" entry is
	// the route default for resources not explicitly listed.
	IngestionTypes map[string]IngestionType
	Options        RunOptions
	WritePolicies  map[string]WritePolicy
	// WorkerConfiguration is the already-resolved worker shape for this run: the
	// pipeline's configuration with the request's override folded in.
	WorkerConfiguration WorkerConfiguration
	// Transform is the yaml transform definition applied between source and
	// sink; empty when the route has no transform node.
	Transform string
}

// ChangedResources lists the resources both specs select whose read shape
// differs between them, by column or partition selection or destination.
// Such a resource has to be read from the beginning again under the new shape.
func (s RunSpec) ChangedResources(previous RunSpec) []string {
	var changed []string
	for _, resource := range s.Resources {
		if !slices.Contains(previous.Resources, resource) {
			continue
		}
		if !sameColumnSelection(s.Columns[resource], previous.Columns[resource]) || !sameColumnSelection(s.Partitions[resource], previous.Partitions[resource]) || s.WritePolicies[resource].DestinationResource != previous.WritePolicies[resource].DestinationResource {
			changed = append(changed, resource)
		}
	}
	return changed
}

func sameColumnSelection(a, b []string) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// SinkConfig returns a resource's resource-scoped sink config, empty when the
// resource sets none.
func (s RunSpec) SinkConfig(resource string) Config {
	return NewConfig(s.SinkConfigs[resource])
}

// SinkWriteIdentity returns the artifact namespace for this destination write.
// Bounded runs retain their existing run-based artifact names.
func (s RunSpec) SinkWriteIdentity() RunID {
	if s.SinkWriteID != "" {
		return s.SinkWriteID
	}
	return s.Run
}

// RunRequest is the caller-facing ask for a run, deduplicated by
// IdempotencyKey; the engine resolves it into a RunSpec.
type RunRequest struct {
	// WritePolicies preserves continuous admission policies and destination-name
	// overrides for bounded runs. Runtime negotiation binds bounded capabilities.
	WritePolicies      map[string]WritePolicy `json:",omitempty"`
	Tenant             TenantID
	PipelineID         string
	PipelineVersionID  string
	IdempotencyKey     string
	Source             Ref
	Sink               Ref
	SourceConnectionID string
	SinkConnectionID   string
	Resources          []string
	Selectors          []string
	SchemaReviews      map[string]schema.Review `json:",omitempty"`
	PendingTables      []string                 `json:",omitempty"`
	// IngestionTypes maps each resource to its ingestion type; the "" entry is
	// the route default for resources not explicitly listed.
	IngestionTypes  map[string]IngestionType
	CheckpointRoute string
	// ReplicationStream identifies CDC/event-stream progress independently of
	// the immutable pipeline version. Generation fences stale route versions.
	ReplicationStream *StreamRef `json:",omitempty"`
	CursorConfigs     map[string]ResourceCursorConfig
	// Columns narrows each resource to the listed source columns.
	Columns map[string][]string `json:",omitempty"`
	// Partitions narrows the partitions each resource backfills.
	Partitions map[string][]string `json:",omitempty"`
	// SinkConfigs holds each resource's resource-scoped sink config.
	SinkConfigs map[string]map[string]any `json:",omitempty"`
	// Resync names resources whose durable progress is discarded before this
	// run reads them, so each one is read from the beginning again.
	Resync     []string `json:",omitempty"`
	Options    RunOptions
	ScheduleID ScheduleID
	// ScheduledFor is the occurrence this request represents; zero when manual.
	ScheduledFor time.Time
	// WorkerConfiguration is resolved at compile time and stamped here, so a
	// later edit to the pipeline cannot reshape a run already requested.
	WorkerConfiguration WorkerConfiguration `json:",omitzero"`
	// Transform is the route's yaml transform definition, empty when none.
	Transform string `json:",omitempty"`
}

// StreamRef identifies one admitted generation of a durable replication stream.
type StreamRef struct {
	ID         string
	Generation int64
}

// RunSubmission carries the persisted request and any transient state that must
// be resolved atomically while admitting it.
type RunSubmission struct {
	Request                  RunRequest
	DesiredReplicationStream *ReplicationStream `json:"-"`
}

// ResourceCursorConfig selects one resource's durable incremental field and
// optional overlap window for late transactions.
//
// Start replaces the first run's backfill with a read of the rows whose
// cursor is greater than it. Only a CursorStartSource accepts it.
type ResourceCursorConfig struct {
	Field           string
	LookbackSeconds int64
	Start           string
}

// ResourceCheckpointKey returns the stable cross-run key for resource. False
// means the request did not originate from a versioned pipeline route.
func (r RunRequest) ResourceCheckpointKey(resource string) (ResourceCheckpointKey, bool) {
	if r.PipelineID == "" || r.CheckpointRoute == "" || resource == "" {
		return ResourceCheckpointKey{}, false
	}
	if r.ReplicationStream != nil && r.ReplicationStream.ID != "" {
		return ResourceCheckpointKey{
			PipelineID: r.PipelineID, PipelineVersionID: r.PipelineVersionID,
			Route: r.CheckpointRoute, Resource: resource,
			ReplicationStreamID: r.ReplicationStream.ID,
		}, true
	}
	if r.PipelineVersionID == "" {
		return ResourceCheckpointKey{}, false
	}
	return ResourceCheckpointKey{
		PipelineID: r.PipelineID, PipelineVersionID: r.PipelineVersionID,
		Route: r.CheckpointRoute, Resource: resource,
	}, true
}

// TypeFor returns the ingestion type governing resource: its per-resource
// entry when one exists, otherwise the route default ("" entry).
func TypeFor(types map[string]IngestionType, resource string) IngestionType {
	if t, ok := types[resource]; ok {
		return t.OrDefault()
	}
	return types[""].OrDefault()
}

// IsCDC reports whether types replicates a change stream. CDC never mixes
// with other types on one route, so any CDC entry means the whole run is CDC.
func IsCDC(types map[string]IngestionType) bool {
	for _, t := range types {
		if IsCDCIngestion(t) {
			return true
		}
	}
	return false
}

// IsCDCIngestion reports whether an ingestion type reads a change stream.
func IsCDCIngestion(t IngestionType) bool {
	switch t.OrDefault() {
	case IngestionCDCMerge, IngestionCDCAppend:
		return true
	default:
		return false
	}
}

// IsCDCAppend reports whether any resource retains the change stream as history.
func IsCDCAppend(types map[string]IngestionType) bool {
	for _, t := range types {
		if t == IngestionCDCAppend {
			return true
		}
	}
	return false
}

// ResourceCheckpointKey returns the stable cross-run key for resource.
func (s RunSpec) ResourceCheckpointKey(resource string) (ResourceCheckpointKey, bool) {
	return RunRequest{
		PipelineID: s.PipelineID, PipelineVersionID: s.PipelineVersionID,
		CheckpointRoute: s.CheckpointRoute, ReplicationStream: s.ReplicationStream,
	}.ResourceCheckpointKey(resource)
}

// RunOptions tunes throughput knobs for a run; zero values defer to engine
// defaults.
type RunOptions struct {
	// DrainToHead is stamped by admission on bounded CDC routes with
	// certified epochs. Older requests retain their checkpoint protocol.
	DrainToHead         bool          `json:",omitempty"`
	Execution           ExecutionMode `json:",omitempty"`
	EpochBoundary       *Boundary     `json:",omitempty"`
	FetchSize           int
	BatchMaxRows        int
	BatchMaxBytes       int64
	RateLimit           *RatePolicy
	SnapshotParallelism int

	// IsolateResourceFailures lets a bounded run continue when one resource
	// fails, committing the healthy resources and reporting the failed ones.
	// False keeps the stop-on-first-error behavior. CDC runs always stop.
	IsolateResourceFailures bool `json:",omitempty"`
	// MaxFailedResources fails the run once more resources than this have
	// failed under isolation. 0 leaves the count unbounded.
	MaxFailedResources int `json:",omitempty"`

	// DisableConformance fails a resource on the first value the sink's types
	// cannot store, instead of altering the value to its best fit and
	// counting it. Lossless changes, such as widening an integer, still apply.
	DisableConformance bool `json:",omitempty"`

	// CheckpointEvery is how many written batches advance the cursor before it is
	// persisted (0 → DefaultCheckpointEvery). Larger values cut DataStore writes at
	// the cost of more redundant re-reads on resume (harmless: the sink is idempotent).
	CheckpointEvery int
}

// DefaultCheckpointEvery persists a resource's cursor every N written batches when
// RunOptions.CheckpointEvery is unset.
const DefaultCheckpointEvery = 25

// WorkerResources sizes the worker that executes a run, shaped like a
// Kubernetes ResourceRequirements: resource name ("cpu", "memory") to quantity
// string ("500m", "2Gi"). A missing key is left off the Job so a namespace
// LimitRange can supply it. Only the Kubernetes dispatcher reads them;
// in-process execution ignores them entirely.
type WorkerResources struct {
	Requests map[string]string
	Limits   map[string]string
}

// IsZero reports whether nothing is set.
func (w WorkerResources) IsZero() bool { return len(w.Requests) == 0 && len(w.Limits) == 0 }

// Merge overlays w's keys onto base, per map, and returns the result. This is
// how a per-run override folds over a pipeline's configured default:
// overriding memory alone leaves the pipeline's CPU in place.
func (w WorkerResources) Merge(base WorkerResources) WorkerResources {
	return WorkerResources{
		Requests: mergeStringMaps(w.Requests, base.Requests),
		Limits:   mergeStringMaps(w.Limits, base.Limits),
	}
}

func mergeStringMaps(over, base map[string]string) map[string]string {
	if len(over) == 0 && len(base) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(over))
	maps.Copy(out, base)
	maps.Copy(out, over)
	return out
}

// WorkerToleration mirrors a Kubernetes toleration verbatim: Operator is
// "Equal" (the default when empty) or "Exists"; Effect is "NoSchedule",
// "PreferNoSchedule", "NoExecute", or empty to match every effect.
type WorkerToleration struct {
	Key      string
	Operator string
	Value    string
	Effect   string
}

// WorkerConfiguration is how a run's worker is shaped, a subset of a Kubernetes
// pod spec. It travels as a whole so adding a knob does not change every
// signature that carries it.
type WorkerConfiguration struct {
	Resources    WorkerResources
	NodeSelector map[string]string
	Tolerations  []WorkerToleration
	// Annotations are set on the worker pod.
	Annotations map[string]string
}

// IsZero reports whether nothing is set.
func (w WorkerConfiguration) IsZero() bool {
	return w.Resources.IsZero() && len(w.NodeSelector) == 0 && len(w.Tolerations) == 0 && len(w.Annotations) == 0
}

// Merge overlays w onto base and returns the result. Resources and
// annotations merge per key; node selector and tolerations replace wholesale
// when set, since merging selector keys from two sources would produce a node
// set neither author asked for.
func (w WorkerConfiguration) Merge(base WorkerConfiguration) WorkerConfiguration {
	out := WorkerConfiguration{
		Resources:    w.Resources.Merge(base.Resources),
		NodeSelector: base.NodeSelector,
		Tolerations:  base.Tolerations,
		Annotations:  mergeStringMaps(w.Annotations, base.Annotations),
	}
	if len(w.NodeSelector) > 0 || len(w.Tolerations) > 0 {
		out.NodeSelector = w.NodeSelector
		out.Tolerations = w.Tolerations
	}
	return out
}

// RunState is the persisted record of a run: its request, per-resource
// progress, and terminal outcome.
type RunState struct {
	Run       RunID
	Tenant    TenantID
	Status    RunStatus
	Request   RunRequest
	Resources []ResourceState
	Records   int64
	Bytes     int64

	// Lifecycle stamps, first-write-wins in the store. Created on insert,
	// scheduled at the occurrence's fire time, requested when run.requested is
	// emitted, started and finished folded from the run's own facts. Zero is
	// unset.
	CreatedAt   time.Time
	ScheduledAt time.Time
	RequestedAt time.Time
	StartedAt   time.Time
	EndedAt     *time.Time
	UpdatedAt   time.Time

	Error      string
	ScheduleID ScheduleID
	// Folded from run.heartbeat facts: cumulative worker CPU time and the
	// peak working set observed over the run.
	CPUSeconds      float64
	MemoryPeakBytes int64
	// ResumeCommandSeq is the bus stream sequence of the run.resume_commanded
	// fact that last reset this run to RunRequested, or 0 when unset.
	ResumeCommandSeq uint64
}

// RunStatus is the lifecycle state of a run or resource.
type RunStatus int

// Run lifecycle states, in rough order of progression.
const (
	RunRequested RunStatus = iota
	RunRunning
	RunCompleted
	RunFailed
	RunCanceled
	RunPaused
	// RunPartial is a run that failed mid-extract but persisted resumable progress.
	// Unlike RunFailed it is not terminal: re-emitting run.requested for the same
	// RunID resumes it from the last checkpoint. Only resumable runs reach it.
	RunPartial
	// RunScheduled is a run pre-created for a schedule's next occurrence, before
	// its fire time. It precedes RunRequested in lifecycle order but is declared
	// last so persisted ordinals stay stable and the zero value stays RunRequested.
	// Owned entirely by the control plane: the scheduler creates it and promotes
	// it to RunRequested at fire; nothing downstream ever sees it.
	RunScheduled
	// ResourceAwaitingReview is a resource-only status. No writes were started.
	ResourceAwaitingReview
	// ResourceSchemaRejected is a table held by a saved decision.
	ResourceSchemaRejected
)

// Workload is what a dispatcher can prove about the worker it launched for a
// run. The reaper reads it to tell a dead run from one that is slow to start
// or alive but silent.
type Workload int

// Workload states, from least to most evidence of a completed attempt.
const (
	// WorkloadAbsent means no workload exists for the run: it was never
	// dispatched, or the platform has already garbage-collected it.
	WorkloadAbsent Workload = iota
	// WorkloadActive means the workload exists and has not finished.
	WorkloadActive
	// WorkloadFinished means the workload ran to a terminal outcome.
	WorkloadFinished
)

func (w Workload) String() string {
	switch w {
	case WorkloadAbsent:
		return "absent"
	case WorkloadActive:
		return "active"
	case WorkloadFinished:
		return "finished"
	}
	return "unknown"
}

// RunResult is the terminal outcome of a run as reported by a RunHandle.
type RunResult struct {
	Status  RunStatus
	Records int64
	Bytes   int64
	URIs    []string
	Error   string
}

// ResourceState is one resource's persisted progress within a run.
type ResourceState struct {
	Run      RunID // owning run — the key a DataStore files this under
	Tenant   TenantID
	Resource string
	Enabled  bool
	Status   RunStatus
	Records  int64
	Bytes    int64
	Error    string
	// Conformed counts the values altered to fit the sink's types, one entry
	// per column and rule. It carries no row values.
	Conformed []ConformedValues
}

// ConformedValues counts the values one conformance rule altered in one
// column of a resource over a run.
type ConformedValues = rowmodel.ConformedValues

// AddConformed folds a batch's alteration count into the resource's totals.
func (r *ResourceState) AddConformed(column, rule, action string, values, repeated int64) {
	for i := range r.Conformed {
		if c := &r.Conformed[i]; c.Column == column && c.Rule == rule && c.Action == action {
			c.Values += values
			c.Repeated += repeated
			return
		}
	}
	r.Conformed = append(r.Conformed, ConformedValues{Column: column, Rule: rule, Action: action, Values: values, Repeated: repeated})
}

// EncodeConformed renders alteration counts for a DataStore column. No counts
// render as "", which a store keeps as NULL.
func EncodeConformed(counts []ConformedValues) (string, error) {
	if len(counts) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(counts)
	if err != nil {
		return "", fmt.Errorf("encode conformance counts: %w", err)
	}
	return string(raw), nil
}

// DecodeConformed reads what EncodeConformed wrote.
func DecodeConformed(raw string) ([]ConformedValues, error) {
	if raw == "" {
		return nil, nil
	}
	var counts []ConformedValues
	if err := json.Unmarshal([]byte(raw), &counts); err != nil {
		return nil, fmt.Errorf("decode conformance counts: %w", err)
	}
	return counts, nil
}

// AlteredValues is the number of values altered across every column and rule.
func (r ResourceState) AlteredValues() int64 {
	var total int64
	for _, c := range r.Conformed {
		total += c.Values - c.Repeated
	}
	return total
}

// RunFilter narrows a DataStore run listing; zero fields match everything.
// Since is inclusive and Until exclusive on StartedAt — a window asks which
// runs ran in it, so runs that never started fall outside either bound.
type RunFilter struct {
	// Tenant scopes the listing. Empty means every tenant: system sweeps
	// like the reaper run unscoped; API paths always set it.
	Tenant            TenantID
	PipelineID        string
	PipelineVersionID *string
	Status            []RunStatus
	Schedule          ScheduleID
	Since             time.Time
	Until             time.Time
	// UpdatedBefore matches runs whose last write is older than it — the
	// staleness probe: heartbeat folds bump UpdatedAt, so a Running run that
	// stops updating has lost its worker.
	UpdatedBefore  time.Time
	Limit          int
	Offset         int
	Search         string
	SortBy         string
	SortDescending bool
}

// SyncSnapshot is a consistent read of a run and its resources at bus
// sequence AtSeq, the anchor a live tail resumes from.
type SyncSnapshot struct {
	Run       RunState
	Resources []ResourceState
	AtSeq     uint64
}

// IngestionType names how a run moves data end to end; it determines both the
// source's read policy and the sink's write policy.
type IngestionType string

// The defined ingestion types, named {read}_{write}: what the source reads
// crossed with how the sink lands it. CDC implies both sides.
const (
	IngestionFullReplace       IngestionType = "full_replace"
	IngestionFullUpsert        IngestionType = "full_upsert"
	IngestionFullAppend        IngestionType = "full_append"
	IngestionIncrementalAppend IngestionType = "incremental_append"
	IngestionIncrementalUpsert IngestionType = "incremental_upsert"
	IngestionIncrementalDelete IngestionType = "incremental_delete"
	IngestionCDCMerge          IngestionType = "cdc_merge"
	IngestionCDCAppend         IngestionType = "cdc_append"
)

// OrDefault substitutes IngestionFullReplace for the empty type.
func (t IngestionType) OrDefault() IngestionType {
	if t == "" {
		return IngestionFullReplace
	}
	return t
}

// WritePolicy returns the sink-side policy this ingestion type implies.
func (t IngestionType) WritePolicy() WritePolicy {
	return WritePolicyForIngestion(t)
}

// WriteCapability returns the capability a sink must offer to serve this type.
func (t IngestionType) WriteCapability() WritePolicyCapability {
	return t.WritePolicy().Capability
}

// SourcePolicy returns the source-side policy this ingestion type implies.
func (t IngestionType) SourcePolicy() SourcePolicy {
	return SourcePolicyForIngestion(t)
}

// WriteCapabilities maps each ingestion type to its required sink capability,
// preserving order — the shape connector Specs advertise.
func WriteCapabilities(types ...IngestionType) []WritePolicyCapability {
	out := make([]WritePolicyCapability, 0, len(types))
	for _, t := range types {
		out = append(out, t.WriteCapability())
	}
	return out
}

// SourcePolicies maps each ingestion type to its source policy, preserving
// order — the shape connector Specs advertise.
func SourcePolicies(types ...IngestionType) []SourcePolicy {
	out := make([]SourcePolicy, 0, len(types))
	for _, t := range types {
		out = append(out, t.SourcePolicy())
	}
	return out
}

// WriteMode is how a sink lands records: append, replace, upsert, delete, or
// CDC merge.
type WriteMode string

// The defined write modes.
const (
	WriteAppend  WriteMode = "append"
	WriteReplace WriteMode = "replace"
	WriteUpsert  WriteMode = "upsert"
	WriteDelete  WriteMode = "delete"
	WriteMerge   WriteMode = "merge"
)

// IngestionFor compiles the independent read and write levers into the
// engine's internal ingestion type. An unspecified write mode defaults to upsert.
func IngestionFor(read ReadMode, write WriteMode) (IngestionType, error) {
	if write == "" {
		write = WriteUpsert
	}
	switch read {
	case ModeFull:
		switch write {
		case WriteReplace:
			return IngestionFullReplace, nil
		case WriteUpsert:
			return IngestionFullUpsert, nil
		case WriteAppend:
			return IngestionFullAppend, nil
		}
	case ModeIncremental:
		switch write {
		case WriteAppend:
			return IngestionIncrementalAppend, nil
		case WriteUpsert:
			return IngestionIncrementalUpsert, nil
		case WriteDelete:
			return IngestionIncrementalDelete, nil
		}
	}
	return "", fmt.Errorf("read mode %q cannot combine with write mode %q", read, write)
}

// WriteModesFor returns the user-selectable write modes compatible with read.
// CDC has no read lever; its pairing with append or merge lives here so no
// caller re-derives it.
func WriteModesFor(read ReadMode) []WriteMode {
	switch read {
	case ModeFull:
		return []WriteMode{WriteAppend, WriteReplace, WriteUpsert}
	case ModeIncremental:
		return []WriteMode{WriteAppend, WriteUpsert}
	case ModeCDC:
		return []WriteMode{WriteAppend, WriteMerge}
	default:
		return nil
	}
}

// DefaultWriteMode is the write mode an edge that names none resolves to:
// upsert where the sink can upsert for read, append otherwise.
func DefaultWriteMode(read ReadMode, sink SinkSpec) WriteMode {
	for _, write := range []WriteMode{WriteUpsert, WriteAppend} {
		if t, err := IngestionFor(read, write); err == nil && ValidateSinkIngestion(sink, t) == nil {
			return write
		}
	}
	return WriteUpsert
}

// String renders a read mode for messages and logs.
func (m ReadMode) String() string {
	switch m {
	case ModeIncremental:
		return "incremental"
	case ModeCDC:
		return "cdc"
	default:
		return "full"
	}
}

// WriteAtomicity is the unit at which a sink's writes become visible.
type WriteAtomicity string

// Atomicity units, smallest to largest.
const (
	AtomicityRecord   WriteAtomicity = "record"
	AtomicityBatch    WriteAtomicity = "batch"
	AtomicityResource WriteAtomicity = "resource"
	AtomicityRun      WriteAtomicity = "run"
)

// CheckpointPolicy is when a cursor may be persisted relative to writes.
type CheckpointPolicy string

// Checkpoint timings, weakest to strongest.
const (
	CheckpointNone        CheckpointPolicy = "none"
	CheckpointAfterBatch  CheckpointPolicy = "after_batch"
	CheckpointAfterCommit CheckpointPolicy = "after_commit"
)

// WriteDurability identifies the sink operation after which an acknowledged
// Apply is recoverable. It is distinct from visibility/atomicity: a sink may
// make one resource visible at a time while still buffering every Apply until
// the run's Commit call.
type WriteDurability string

const (
	// DurabilityAfterApply means a successful Apply is recoverable without the
	// run's Commit call.
	DurabilityAfterApply WriteDurability = "after_apply"
	// DurabilityAfterCommit means Apply only stages data and checkpoints must
	// remain tentative until Commit succeeds.
	DurabilityAfterCommit WriteDurability = "after_commit"
)

// WritePolicyCapability is what a sink must support to serve a write mode:
// key/order requirements, accepted operations, and atomicity.
type WritePolicyCapability struct {
	Mode          WriteMode
	RequiresPK    bool
	RequiresOrder bool
	AcceptsOps    []Operation
	Atomicity     WriteAtomicity
	Durability    WriteDurability
}

// VersionStrategy selects the ordering value an insert-based upsert sink uses
// when several records share the same primary key.
type VersionStrategy string

const (
	// VersionInsertOrder leaves conflict ordering to the sink's insertion and
	// merge semantics. It is the fallback when no row-level cursor is available.
	VersionInsertOrder VersionStrategy = "insert_order"
	// VersionCursor orders rows by the source field used for incremental reads.
	// The field must be present, non-null, and advance on every source update.
	VersionCursor VersionStrategy = "cursor"
)

// VersionPolicy tells a sink how to resolve competing values for one primary
// key. Field and its types are populated for VersionCursor; they are empty for
// VersionInsertOrder.
type VersionPolicy struct {
	Strategy VersionStrategy
	Field    string
	Logical  LogicalType
	Native   string
}

// Eventually we might want to track a deleted-at tombstone alongside the
// version cursor, but the engine and API do not support tombstones yet.
//
// type TombstonePolicy struct {
// 	Field string // e.g. deleted_at; non-null means deleted
// }

// WritePolicy binds a capability to one resource's keys and checkpoint timing
// — the per-resource contract handed to a sink via ApplyOptions.
type WritePolicy struct {
	// DestinationResource overrides the sink name without changing source progress identity.
	DestinationResource string
	Capability          WritePolicyCapability
	Resource            string
	Keys                []string
	Version             VersionPolicy
	Checkpoint          CheckpointPolicy
}

// Accepts reports whether the capability admits op; an empty AcceptsOps
// admits everything.
func (c WritePolicyCapability) Accepts(op Operation) bool {
	if len(c.AcceptsOps) == 0 {
		return true
	}
	return slices.Contains(c.AcceptsOps, op)
}

// ValidateOps rejects the first row whose operation the policy does not accept.
// A nil ops (all inserts) is accepted by every policy.
func (p WritePolicy) ValidateOps(resource string, ops []Operation) error {
	if len(p.Capability.AcceptsOps) == 0 {
		return nil
	}
	for _, op := range ops {
		if !p.Capability.Accepts(op) {
			return fmt.Errorf("write policy %q does not accept %s row for resource %q", p.Capability.Mode, OperationName(op), resource)
		}
	}
	return nil
}

func (m WriteMode) allowsPartialUpdates() bool { return m == WriteMerge }

// ValidateBatch checks keyed writes have non-null, non-empty identity and rejects operations
// the policy does not accept. Nullable source IDs remain valid for unkeyed writes.
func (p WritePolicy) ValidateBatch(resource string, batch *arrowbatch.Batch) error {
	if batch.HasPartialUpdates() && !p.Capability.Mode.allowsPartialUpdates() {
		return fmt.Errorf("resource %q requires merge for partial updates", resource)
	}
	if p.Capability.RequiresPK && batch.NumRows() > 0 {
		for _, key := range p.Keys {
			indices := batch.Rows().Schema().FieldIndices(key)
			if len(indices) != 1 {
				return fmt.Errorf("write policy %q requires key %q in resource %q", p.Capability.Mode, key, resource)
			}
			col := batch.Rows().Column(indices[0])
			if col.NullN() > 0 {
				return fmt.Errorf("write policy %q: resource %q contains null primary key %q; cannot safely reconcile these records", p.Capability.Mode, resource, key)
			}
			if i := blankKey(col); i >= 0 {
				return fmt.Errorf("write policy %q: resource %q contains empty primary key %q at row %d; cannot safely reconcile these records", p.Capability.Mode, resource, key, i)
			}
		}
	}
	if len(p.Capability.AcceptsOps) == 0 {
		return nil
	}
	for i := range batch.NumRows() {
		op := batch.Op(i)
		if !p.Capability.Accepts(op) {
			return fmt.Errorf("write policy %q does not accept %s row for resource %q", p.Capability.Mode, OperationName(op), resource)
		}
	}
	return nil
}

// blankKey returns the first row whose non-null key value is empty or only
// whitespace, or -1. Numeric, temporal and other fixed-width values always
// render as text and are never blank, so only text and binary are inspected,
// without rendering anything.
func blankKey(col arrow.Array) int {
	switch c := col.(type) {
	case interface{ Value(int) string }: // string, large string, string view
		for i := range col.Len() {
			if strings.TrimSpace(c.Value(i)) == "" {
				return i
			}
		}
		return -1
	case interface{ Value(int) []byte }: // binary forms, rendered as base64
		for i := range col.Len() {
			if len(c.Value(i)) == 0 {
				return i
			}
		}
		return -1
	}
	if _, fixed := col.DataType().(arrow.FixedWidthDataType); fixed {
		return -1
	}
	for i := range col.Len() {
		if strings.TrimSpace(col.ValueStr(i)) == "" {
			return i
		}
	}
	return -1
}

// OperationName renders an Operation for error messages and logs.
func OperationName(op Operation) string {
	switch op {
	case OpInsert:
		return "insert"
	case OpUpdate:
		return "update"
	case OpDelete:
		return "delete"
	default:
		return fmt.Sprintf("operation(%d)", op)
	}
}

// SourcePolicy is the read-side contract an ingestion type implies: mode,
// emitted operations, ordering, and checkpoint timing.
type SourcePolicy struct {
	Mode          ReadMode
	EmitsOps      []Operation
	Ordered       bool
	Checkpointing CheckpointPolicy
}

// IngestionPlan is the resolved policy set for a run: per-resource write
// policies, each bound from its resource's own ingestion type.
type IngestionPlan struct {
	// IngestionTypes contains effective per-resource modes after keyless fallback.
	IngestionTypes map[string]IngestionType
	Ordering       Ordering
	WritePolicies  map[string]WritePolicy
	RequiresCDC    bool
}

// WritePolicyForIngestion derives the canonical sink-side policy for an
// ingestion type; keys and resource are bound later, per resource.
func WritePolicyForIngestion(t IngestionType) WritePolicy {
	capability := WritePolicyCapability{
		AcceptsOps: []Operation{OpInsert},
		Atomicity:  AtomicityBatch,
		Durability: DurabilityAfterApply,
	}
	checkpoint := CheckpointNone

	switch t.OrDefault() {
	case IngestionFullReplace:
		capability.Mode = WriteReplace
		capability.Atomicity = AtomicityResource
	case IngestionFullUpsert:
		capability.Mode = WriteUpsert
		capability.RequiresPK = true
		checkpoint = CheckpointAfterBatch
	case IngestionIncrementalUpsert:
		capability.Mode = WriteUpsert
		capability.RequiresPK = true
		capability.AcceptsOps = []Operation{OpInsert, OpUpdate}
		checkpoint = CheckpointAfterBatch
	case IngestionFullAppend:
		capability.Mode = WriteAppend
	case IngestionIncrementalAppend:
		capability.Mode = WriteAppend
		capability.AcceptsOps = []Operation{OpInsert, OpUpdate}
		checkpoint = CheckpointAfterBatch
	case IngestionIncrementalDelete:
		capability.Mode = WriteDelete
		capability.RequiresPK = true
		capability.AcceptsOps = []Operation{OpDelete}
		checkpoint = CheckpointAfterBatch
	case IngestionCDCMerge:
		capability.Mode = WriteMerge
		capability.RequiresPK = true
		capability.RequiresOrder = true
		capability.AcceptsOps = []Operation{OpInsert, OpUpdate, OpDelete}
		checkpoint = CheckpointAfterCommit
	case IngestionCDCAppend:
		capability.Mode = WriteAppend
		capability.RequiresPK = true
		capability.RequiresOrder = true
		capability.AcceptsOps = []Operation{OpInsert, OpUpdate, OpDelete}
		checkpoint = CheckpointAfterCommit
	}

	policy := WritePolicy{Capability: capability, Checkpoint: checkpoint}
	if capability.Mode == WriteUpsert {
		policy.Version.Strategy = VersionInsertOrder
	}
	return policy
}

// SourcePolicyForIngestion derives the canonical read-side policy for an
// ingestion type.
func SourcePolicyForIngestion(t IngestionType) SourcePolicy {
	switch t.OrDefault() {
	case IngestionCDCMerge, IngestionCDCAppend:
		return SourcePolicy{
			Mode:          ModeCDC,
			EmitsOps:      []Operation{OpInsert, OpUpdate, OpDelete},
			Ordered:       true,
			Checkpointing: CheckpointAfterCommit,
		}
	case IngestionFullUpsert:
		return SourcePolicy{
			Mode:          ModeFull,
			EmitsOps:      []Operation{OpInsert},
			Checkpointing: CheckpointAfterBatch,
		}
	case IngestionIncrementalAppend, IngestionIncrementalUpsert, IngestionIncrementalDelete:
		return SourcePolicy{
			Mode:          ModeIncremental,
			EmitsOps:      []Operation{OpInsert, OpUpdate},
			Ordered:       true,
			Checkpointing: CheckpointAfterBatch,
		}
	default:
		return SourcePolicy{
			Mode:          ModeFull,
			EmitsOps:      []Operation{OpInsert},
			Checkpointing: CheckpointNone,
		}
	}
}

// CheckpointCoverage describes whether none, some, or all selected resources
// can resume from a durable source cursor.
type CheckpointCoverage uint8

const (
	// CheckpointCoverageNone means no selected resource has a resumable cursor.
	CheckpointCoverageNone CheckpointCoverage = iota
	// CheckpointCoverageSome means only some selected resources have resumable cursors.
	CheckpointCoverageSome
	// CheckpointCoverageAll means every selected resource has a resumable cursor.
	CheckpointCoverageAll
)

// CheckpointCoverageFor returns the read-side checkpoint coverage for a run.
func CheckpointCoverageFor(resources []string, types map[string]IngestionType) CheckpointCoverage {
	total, checkpointed := 0, 0
	if len(resources) > 0 {
		for _, resource := range resources {
			total++
			if SourcePolicyForIngestion(TypeFor(types, resource)).Checkpointing != CheckpointNone {
				checkpointed++
			}
		}
	} else {
		for _, ingestionType := range types {
			total++
			if SourcePolicyForIngestion(ingestionType).Checkpointing != CheckpointNone {
				checkpointed++
			}
		}
	}
	switch checkpointed {
	case 0:
		return CheckpointCoverageNone
	case total:
		return CheckpointCoverageAll
	default:
		return CheckpointCoverageSome
	}
}

// ExecutionSpec snapshots persisted execution settings without resolving secrets.
func (s RunState) ExecutionSpec() RunSpec {
	r := s.Request
	return RunSpec{
		Tenant: r.Tenant, Run: s.Run, StartedAt: s.StartedAt,
		PipelineID: r.PipelineID, PipelineVersionID: r.PipelineVersionID,
		SourceConnectionID: r.SourceConnectionID, SinkConnectionID: r.SinkConnectionID,
		CheckpointRoute:   r.CheckpointRoute,
		ReplicationStream: r.ReplicationStream,
		CursorConfigs:     r.CursorConfigs,
		Columns:           r.Columns,
		Partitions:        r.Partitions,
		SinkConfigs:       r.SinkConfigs,
		Resync:            r.Resync,
		Source:            r.Source, Sink: r.Sink, Resources: r.Resources, Selectors: r.Selectors, PendingTables: r.PendingTables, SchemaReviews: r.SchemaReviews,
		IngestionTypes: r.IngestionTypes, Options: r.Options,
		WorkerConfiguration: r.WorkerConfiguration,
		WritePolicies:       r.WritePolicies,
		Transform:           r.Transform,
	}
}
