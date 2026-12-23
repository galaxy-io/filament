package filament

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// ExecutionMode selects bounded or continuous execution independently of input semantics.
type ExecutionMode string

// Execution modes retain bounded behavior as the default.
const (
	ExecutionBounded    ExecutionMode = "bounded"
	ExecutionContinuous ExecutionMode = "continuous"
)

// Normalize maps the compatibility zero value to bounded execution.
func (e ExecutionMode) Normalize() ExecutionMode {
	if e == "" {
		return ExecutionBounded
	}
	return e
}

// ErrContinuousDisabled reports that the continuous runtime is unavailable.
var ErrContinuousDisabled = errors.New("continuous execution is disabled")

// Validate checks the mode, independently of runtime availability.
func (e ExecutionMode) Validate() error {
	switch e.Normalize() {
	case ExecutionBounded, ExecutionContinuous:
		return nil
	default:
		return fmt.Errorf("unknown execution mode %q", e)
	}
}

type (
	// InputSemantics describes whether input consists of rows, changes, or messages.
	InputSemantics string
	// Ordering identifies a source guarantee or destination ordering requirement.
	Ordering string
	// DeliveryGuarantee describes input replay and loss semantics.
	DeliveryGuarantee string
	// ReplayGuarantee describes what a replay from certified positions
	// delivers.
	ReplayGuarantee string
)

// Source input, ordering, and delivery capabilities are negotiated independently.
const (
	InputRows                     InputSemantics    = "rows"
	InputChanges                  InputSemantics    = "changes"
	InputMessages                 InputSemantics    = "messages"
	OrderingNone                  Ordering          = "none"
	OrderingPartition             Ordering          = "partition"
	OrderingTransaction           Ordering          = "transaction"
	OrderingGlobalStrict          Ordering          = "global_strict"
	DeliveryReplayableAtLeastOnce DeliveryGuarantee = "replayable_at_least_once"
	DeliveryBestEffort            DeliveryGuarantee = "best_effort"
	// ReplayRepeatable promises that a replay from certified positions
	// delivers the same records in the same order as the reads that certified
	// past them did. A source change that could break this, such as a failover
	// to another server, must start a new domain incarnation.
	ReplayRepeatable ReplayGuarantee = "repeatable"
)

// StreamCapabilities describes source input, ordering, and replay guarantees.
type StreamCapabilities struct {
	// EmitsOps defaults to inserts for rows/messages; changes must declare operations.
	EmitsOps []Operation
	Input    InputSemantics
	Ordering []Ordering
	Delivery DeliveryGuarantee
	// Replay is empty for a source whose replay can deliver other records or
	// another order, such as one that resumes on another server after a
	// failover.
	Replay ReplayGuarantee
}

// Boundary defines soft record, byte, idle, and age targets for one epoch.
// Complete source transactions may exceed these targets.
type Boundary struct {
	MaxRecords      int
	MaxBytes        int64
	MaxWait, MaxAge time.Duration
}

type (
	// StreamMeta carries optional native event metadata alongside a row.
	StreamMeta = rowmodel.StreamMeta
	// EventIdentity identifies a source event independently of ingestion attempts.
	EventIdentity = rowmodel.EventIdentity
	// DomainKey identifies an ordering domain within a source incarnation.
	DomainKey = rowmodel.DomainKey
	// Position stores codec-encoded source progress.
	Position = rowmodel.Position
	// DomainPosition pairs a domain with its position for serialization.
	DomainPosition = rowmodel.DomainPosition
	// DomainPositions maps source ordering domains to their bookmarks.
	DomainPositions = rowmodel.DomainPositions
	// PositionOrder reports codec-defined ordering between compatible positions.
	PositionOrder = rowmodel.PositionOrder
	// PositionCodec defines validation, comparison, and canonicalization for progress.
	PositionCodec = rowmodel.PositionCodec
	// CodecResolver finds a position codec by name and version.
	CodecResolver = rowmodel.CodecResolver
	// Control carries standalone source boundary evidence.
	Control = rowmodel.Control
	// ControlKind distinguishes transaction, progress, and membership markers.
	ControlKind = rowmodel.ControlKind
	// ResourceDomainRef relates a resource to a shared source ordering domain.
	ResourceDomainRef = rowmodel.ResourceDomainRef
)

// Neutral comparison outcomes and control kinds retain their rowmodel meanings.
const (
	PositionIncomparable = rowmodel.PositionIncomparable
	PositionEqual        = rowmodel.PositionEqual
	PositionBefore       = rowmodel.PositionBefore
	PositionAfter        = rowmodel.PositionAfter
	ControlUnspecified   = rowmodel.ControlUnspecified
	TxnBegin             = rowmodel.TxnBegin
	TxnEnd               = rowmodel.TxnEnd
	ProgressBoundary     = rowmodel.ProgressBoundary
	MemberActivated      = rowmodel.MemberActivated
	KnownNewKeys         = rowmodel.KnownNewKeys
	Truncate             = rowmodel.Truncate
)

// StreamSource is an optional native factory for reusable source sessions.
type StreamSource interface {
	// Lookup resolves pure position codecs without configuration or network access.
	// The connector also registers these codecs for runtime persistence at composition.
	CodecResolver
	OpenStream(context.Context, StreamOpenOpts) (StreamSession, error)
}

// ValidateContinuous checks replayable input against the sink write policies.
func ValidateContinuous(source ConnectorSpec, sink SinkSpec) error {
	if source.Stream == nil {
		return errors.New("source does not advertise streaming support")
	}
	for _, policy := range sink.Capabilities.WritePolicies {
		if _, err := PlanContinuousWrite(source, sink, policy.Mode); err == nil {
			return nil
		}
	}
	return errors.New("source and sink have no compatible streaming write policy")
}

// StreamOpenOpts supplies selected resources, durable resume state, and admitted ownership.
type StreamOpenOpts struct {
	// LegacyCDCPosition seeds the log when no certified position exists.
	// Deprecated(legacy-cdc): Remove after checkpoint migration.
	LegacyCDCPosition string `json:",omitempty"`
	// Tenant owns the stream. Sources that partition shared infrastructure by
	// tenant, such as the webhook inbox, scope their reads with it.
	Tenant TenantID
	// MessageSchemaPolicy opts into batch-boundary negotiation. Empty retains
	// fixed first-message inference. Layouts come from certified progress only.
	MessageSchemaPolicy schema.Policy
	MessageSchemas      map[string]schema.MessageLayout
	// SourceConnectionID identifies the connection used during stream planning.
	SourceConnectionID string
	// CheckAuthority verifies current admitted ownership before provider acknowledgements,
	// including already-certified redeliveries suppressed during Read. It must honor
	// cancellation and be safe alongside lease renewal. Resume positions alone do
	// not grant acknowledgement authority.
	CheckAuthority func(context.Context) error

	// ReportResourceError persists a resource-local startup failure; nil clears a
	// previous failure after successful resolution. A reporting error is fatal.
	// Sources must fail closed when no reporter is supplied.
	ReportResourceError func(context.Context, string, error) error

	Resources          []string
	CommittedPositions DomainPositions
	// Membership is each resource's standing in the stream. A pending resource
	// has no baseline yet; the session reads one before streaming its changes
	// and reports it in Coverage.Activated once that baseline is complete.
	Membership         map[string]ReplicationStreamResourceStatus
	MembershipRevision int64
	Attempt            AttemptRef
	// Retains names the resources whose destination merges changes and keeps
	// the rows it holds when a baseline starts over, because its sink ignores
	// Truncate. A new baseline cannot show which of those rows the source
	// deleted, so the session must deliver the deletes that precede it.
	Retains map[string]bool
	// Appends names the resources whose destination appends every change, as a
	// history. A baseline row must not repeat a change the session delivers.
	Appends map[string]bool
	// PartialUpdates permits updates to inherit non-key fields by resource.
	PartialUpdates map[string]bool
}

// StreamSession owns its connection and protocol liveness under backpressure.
// Read and Acknowledge are serialized. Cancel and join an outstanding call before
// Close; concurrent Close is not required. Cancellation is never a safe boundary.
// Read returns candidate complete-source coverage; only the coordinator can
// certify pipeline completion and durability. Acknowledge receives certified
// coverage and must still check current provider authority.
type StreamSession interface {
	Read(context.Context, StreamRecordSink, Boundary) (Coverage, error)
	Acknowledge(context.Context, Coverage) error
	Close(context.Context) error
}

// DrainableSession can finish at a fixed log position. Call DrainComplete
// before the first Read, after each acknowledged epoch and after idle reads.
// It fixes the target once all baseline windows are durable. A true result
// ends the attempt without another Read.
type DrainableSession interface {
	StreamSession
	DrainComplete(context.Context) (bool, error)
}

// StreamMembershipObserver is an optional StreamSession capability for
// sessions that activate members one baseline at a time. Certifying an
// activation moves the stream's membership revision. The runner reports the
// reloaded revision before the session's next Read, so later MemberActivated
// controls carry it. It is serialized with Read and Acknowledge.
type StreamMembershipObserver interface {
	MembershipChanged(revision int64)
}

// StreamRecordSink extends row writing with owner-ordered source boundary controls.
// Control runs on the producer owner, flushes affected builders synchronously,
// and returns success only after preceding Apply calls and integrity checks
// complete. It does not commit a sink epoch or certify durable progress.
type StreamRecordSink interface {
	RecordSink
	Control(context.Context, Control) error
}

// MessageSchemaSource supports batch probing and restoration of accepted layouts.
// The runner calls this method only when the destination enables schema policy.
// Implementations must validate the whole batch before emitting any rows.
type MessageSchemaSource interface {
	StreamSource
	OpenMessageStream(context.Context, StreamOpenOpts) (StreamSession, error)
}

// MessageSchemaRecordSink admits a message layout before any rows in an epoch.
// The returned builder replaces the resource's previous builder when needed.
type MessageSchemaRecordSink interface {
	StreamRecordSink
	MessageBuilder(context.Context, string, rowmodel.Schema, schema.MessageLayout) (RowWriter, error)
}

// SchemaPolicySink exposes the sink's configured migration rules after Open.
type SchemaPolicySink interface {
	Schematized
	SchemaPolicy() schema.Policy
}

// ValidateStreamAttempt checks admitted continuous ownership against duplicated
// run/dispatch identities. It does not grant authority or check runtime support.
// Bounded specifications do not interpret this optional continuous context.
func (s RunSpec) ValidateStreamAttempt() error {
	if err := s.Options.Execution.Validate(); err != nil {
		return err
	}
	if s.Options.Execution.Normalize() != ExecutionContinuous && !s.Options.DrainToHead {
		return nil
	}
	if s.StreamAttempt == nil {
		return errors.New("stream: admitted attempt required")
	}
	a := s.StreamAttempt
	if err := a.Validate(); err != nil {
		return err
	}
	if (s.Run != "" && s.Run != a.RunID) || (s.ExecutionID != "" && s.ExecutionID != a.ExecutionID) ||
		(s.ReplicationStream != nil && (s.ReplicationStream.ID != a.StreamID || s.ReplicationStream.Generation != a.Generation)) {
		return errors.New("stream: run identity conflicts with admitted attempt")
	}
	return nil
}
