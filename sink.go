package filament

import (
	"context"
	"slices"
	"time"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
)

// Sink owns a destination session independently of source execution mode.
// Open acquires session resources. Begin starts a finite write. Apply borrows
// its batch only for the call. Commit establishes the advertised durability for
// every successful Apply. Abort cleans up unfinished writes according to the
// write policy; it does not promise rollback of already durable effects. Close
// releases session resources and pending in-memory work, including after a
// failed Open. Close reports an error when cleanup cannot establish that
// destination work has stopped. An Apply or Commit error alone is not proof
// of failed cleanup.
//
// The runner serializes lifecycle calls and joins all Apply calls before Commit,
// Abort, or Close. It never retries Apply or an ambiguous Commit in the same
// session. ReusableSession admits repeated Begin/Commit boundaries. A bounded
// run uses one boundary. Source progress and ownership belong to the runner
// and are never passed to the sink.
type Sink interface {
	Spec() SinkSpec // identity + config schema + capabilities (powers the catalog)
	Open(ctx context.Context, run RunSpec) error
	Begin(ctx context.Context) error
	Apply(ctx context.Context, b *arrowbatch.Batch, opts ApplyOptions) (WriteReceipt, error)
	Commit(ctx context.Context) error
	Abort(ctx context.Context) error
	Close(ctx context.Context) error
	Name() string
}

// ApplyOptions carries the per-resource write policy governing one Apply.
type ApplyOptions struct {
	Policy WritePolicy
	// KnownNewKeys reports that no row in the batch has a key the destination
	// holds or that this epoch wrote before it. A sink whose merge is costly
	// can then land the rows as plain inserts, skipping key lookups, deletes
	// and file rewrites, which is what lets a large baseline fit a worker. It
	// is set only for a BaselineSink, and only for insert rows a source marked
	// with a KnownNewKeys control. A sink that merges them anyway is still
	// correct, only slower.
	KnownNewKeys bool
	// Landing names the rows KnownNewKeys marks. A replay of an epoch whose
	// commit landed but was never certified carries the same name, and its
	// rows are among those already landed.
	Landing string
}

// BaselineSink is the optional sink contract for baselines that a source
// reads in windows across several epochs. Its first window empties the
// destination with Truncate, and later windows mark rows whose keys the
// destination cannot hold, which ApplyOptions.KnownNewKeys reports. A source
// keeps a resource's other rows out of an epoch that marks it, so a sink may
// land the marked rows as an append, or as a replace after a truncate. Rows
// that follow a truncate unmarked may repeat a key, so a sink still folds
// them. A sink that appends marked rows must skip a Landing it already
// committed, or a replay would land them twice.
type BaselineSink interface {
	Sink
	// Truncate empties resource's destination in the current epoch. The
	// pipeline calls it in order with Apply, before any of the resource's
	// rows in the epoch.
	Truncate(ctx context.Context, resource string) error
}

// Schematized is the optional sink contract for typed DDL: materialize a
// resource's schema before its records arrive. The runner supplies destination
// resource names consistently to Open, EnsureSchema, and Apply.
type Schematized interface {
	EnsureSchema(ctx context.Context, resource string, schema RecordSchema) error
}

// CommitBytesReporter is the optional sink contract for bytes a sink writes
// during Commit that no WriteReceipt reported, such as a file format's trailer
// or output an encoder held back. After a successful Commit the runner adds
// them to the resource and run byte totals. CommitBytes reports the boundary
// that just committed, keyed by resource.
type CommitBytesReporter interface {
	CommitBytes() map[string]int64
}

// EpochBounded is the optional sink contract for a continuous epoch boundary
// that depends on the pipeline's sink config. It replaces
// SinkCapabilities.PreferredEpochBoundary. Options.EpochBoundary still wins.
type EpochBounded interface {
	EpochBoundary(cfg Config) (Boundary, error)
}

// ReplayBound is the optional sink contract for a sink whose pipeline config
// can promise a guarantee that only holds when a replay repeats the records
// it replays, such as exactly-once delivery that skips what a replay already
// landed. A continuous run whose source does not declare ReplayRepeatable
// fails planning when RequiresRepeatableReplay reports true.
type ReplayBound interface {
	RequiresRepeatableReplay(cfg Config) (bool, error)
}

// EvidenceSink is the optional sink contract for destination-owned state that
// a continuous epoch certifies together with its source positions, such as a
// destination stream's identity and the last offset a commit made durable.
// Both methods key evidence by the destination resource names the sink sees in
// Apply. Before each epoch's Begin, ResumeEvidence receives the latest
// certified evidence of each of the run's resources that has any, and whether
// a replay repeats that resource's rows. After the
// epoch's last Apply and before Commit, Evidence reports what that Commit makes
// durable, with exactly one entry for each resource the epoch wrote. A missing
// or extra entry, an invalid value, or a payload over 4 KiB fails the epoch
// before Commit.
//
// The store keeps evidence in the same transaction as the epoch's positions.
// When an attempt ends after Commit and before certification, the next attempt
// replays the epoch from the previous certified positions and resumes the sink
// with the evidence certified with them. When ResumedEvidence.Repeats is set,
// the sink can tell which replayed rows it already landed and skip them.
// Otherwise it lands them all again. ResumedEvidence.ThisAttempt tells evidence
// the current attempt certified from evidence an earlier attempt left. An epoch that writes a resource without
// evidence, such as one whose sink reported false from KeepsEvidence, drops
// the resource's evidence, so a later write that keeps evidence starts as it
// would in a first epoch. A resync, a destination change, or a resource that
// rejoins the stream restarts the resource's baseline. Whether that baseline
// empties the destination depends on the sink and the write policy: an append
// policy, or a sink that is not a BaselineSink, keeps what it holds. The store
// cannot tell which applies, so it drops the resource's evidence in the same
// transaction as its baseline progress and the restarted baseline resumes with
// none. A replay of its first epoch then behaves as it would for a sink
// without evidence. Certified evidence is otherwise kept by source resource,
// so put what identifies the destination in the payload and ignore evidence
// that names another. A retried certification compares certificate bytes, so
// the sink must report the same evidence for the same writes. Bounded runs
// never call either method.
//
// The contract is fixed by the sink's type, while its config can turn it off.
// After Open, KeepsEvidence reports whether this write keeps evidence. A sink
// that reports false is treated as one without the contract, and the runner
// calls neither method on it.
type EvidenceSink interface {
	KeepsEvidence() bool
	ResumeEvidence(ctx context.Context, certified map[string]ResumedEvidence) error
	Evidence() (map[string]ReceiptEvidence, error)
}

// ResumedEvidence is one resource's certified evidence as ResumeEvidence
// hands it over.
type ResumedEvidence struct {
	Evidence ReceiptEvidence
	// Repeats reports that a replay delivers the resource's rows again, in the
	// same order, from the certified positions, so the sink may skip the
	// leading rows it already landed after Evidence. The runner sets it once
	// per attempt, when the source promises strict global order and the
	// resource was an active member with no unfinished baseline as the attempt
	// started. A replayed baseline window can hold fewer rows than the one it
	// replays, and a source without strict order can interleave its domains
	// differently, so without Repeats the sink lands every replayed row.
	Repeats bool
	// ThisAttempt reports that an earlier epoch of the current attempt
	// certified Evidence. It is false for evidence an earlier attempt
	// certified, which a worker of that attempt that has not stopped yet may
	// still be writing past.
	ThisAttempt bool
}

// SinkSpec is a sink's self-description: identity, config schema, and
// capabilities. It powers the catalog.
type SinkSpec struct {
	Name         string
	DisplayName  string
	Description  string
	DarkLogoURL  string
	LightLogoURL string
	Version      string
	IsPreview    bool
	Config       ConfigSchema
	Capabilities SinkCapabilities

	// Types bounds the values this sink can store, independent of any
	// narrower limits on individual destination columns.
	Types conform.Profile

	// SchemaField names the pipeline-scoped config field holding where the
	// sink lands this pipeline's output — a schema, namespace, database, or
	// key prefix — so the server can default it from the source connection's
	// normalized name. Empty for sinks without one.
	SchemaField string
}

// DestinationProfiler optionally reports live column limits before schema
// preparation. The name is the resolved destination table. Return an empty
// destination for a missing table and an error if inspection failed.
type DestinationProfiler interface {
	DestinationColumns(ctx context.Context, table string) (conform.Destination, error)
}

// SinkCapabilities advertises the optional contracts and write modes a sink
// supports, so the engine can match it to an ingestion type.
type SinkCapabilities struct {
	// PartialUpdateModes lists modes that preserve omitted update fields.
	// Only WriteMerge can currently receive partial updates.
	PartialUpdateModes []WriteMode
	// ReusableSession permits repeated Begin/Commit boundaries on one open sink.
	// Otherwise the runner opens a fresh instance for each finite write.
	ReusableSession bool
	Schematized     bool
	// EncodedIntegrity requires Apply to verify the final serialized bytes at
	// its write boundary and return the resulting EncodedCRC as evidence.
	EncodedIntegrity bool
	WritePolicies    []WritePolicyCapability
	// PreferredBatchRows is the sink's preferred rows per Apply, used when the
	// run does not set Options.BatchMaxRows.
	// 0 defers to the engine default.
	PreferredBatchRows int
	// PreferredBatchBytes is the sink's preferred approximate unencoded value
	// bytes per Apply, used when the run does not set Options.BatchMaxBytes.
	// 0 defers to the engine default.
	PreferredBatchBytes int64
	// PreferredFlushInterval is used when the pipeline does not explicitly
	// choose a flush interval. Zero uses the engine default.
	PreferredFlushInterval time.Duration
	// PreferredEpochBoundary is used for continuous runs when the run does not
	// set Options.EpochBoundary. Nil uses the engine default for the session kind.
	PreferredEpochBoundary *Boundary
}

// SupportsPartialUpdates checks both the engine contract and the sink's advertised modes.
func (c SinkCapabilities) SupportsPartialUpdates(mode WriteMode) bool {
	return mode.allowsPartialUpdates() && slices.Contains(c.PartialUpdateModes, mode)
}
