// Package pipeline implements the builder → writer → integrity extraction loop.
//
// A Source opens one filament.RowWriter per (resource, part) on the inlet and
// appends rows into it. The writer is an arrowbatch.Builder that flushes an
// owned arrowbatch.Batch on a row or byte threshold, or at the next row once the flush
// timer has asked. A resource with transform steps routes its batches through a
// pool of transformer goroutines first, which apply the compiled plan and hand
// the result on; other resources go straight to the writer channel. A pool of
// writer goroutines hands each batch to the Sink: the
// writer computes the read-side CRC and compares it against the Sink's write-side
// CRC, publishing facts (batch buffered/written, integrity verified, chunk
// divergence) via an injected emit callback. The pipeline owns no bus, sink-format,
// or orchestration knowledge; that lives in the engine that drives it.
package pipeline

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	schemadrift "github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/transform"
)

// defaultBatchRows is used when Config.Options.BatchMaxRows is unset.
const defaultBatchRows = 8_192

// defaultBatchBytes is used when neither Config.Options.BatchMaxBytes nor the
// sink states a limit, so wide rows cannot grow a batch without bound.
const defaultBatchBytes = 64 << 20

// defaultFlushInterval bounds how long a partial batch waits before flushing.
const defaultFlushInterval = time.Second

// Config constructs a Pipeline. Tenant/Run stamp the batches and facts; Sink
// receives batches; Emit publishes facts (nil → discarded). The Sink's Open and
// Commit/Abort are the engine's responsibility, not the pipeline's — the pipeline
// only calls Apply.
type Config struct {
	MessageSchemaPolicy schemadrift.Policy
	MessageSchemas      map[string]schemadrift.MessageLayout
	// PrepareSchema runs once per admitted resource layout, on the writer,
	// before its first Apply, with the layout the sink receives: after the
	// transform, CDC history and lineage. Live message layouts change only
	// between epochs.
	PrepareSchema func(context.Context, string, rowmodel.Schema) error
	Tenant        filament.TenantID
	Run           filament.RunID
	Sink          filament.Sink
	Emit          func(events.Fact) // nil → facts discarded
	WritePolicies map[string]filament.WritePolicy
	Options       filament.RunOptions
	FlushInterval time.Duration   // sink preference, otherwise 1s
	Log           filament.Logger // optional
	NextSeq       func() uint64
	Allocator     memory.Allocator // optional; defaults to Arrow's allocator
	Audit         *AuditConfig
	// Transform is compiled per resource against the source's supplied schema
	// when its first builder opens. A resource it names has every batch
	// transformed before the read-side CRC; other resources pass through.
	Transform *transform.Definition
	// Contracts and Functions back alchemy steps.
	Contracts     transform.Contracts
	Functions     transform.FunctionService
	FunctionBatch FunctionBatch
	// Failures decides whether a resource-scoped failure quarantines its
	// resource or stops the run. The zero value stops the run.
	Failures FailurePolicy
	// Conformance fits every batch to the sink's types before it is written.
	// Nil leaves batches as the source, or the transform, produced them.
	Conformance *Conformance
	// RowQuarantineLimit enables sink-side quarantine when positive.
	RowQuarantineLimit int
	// SourceCheckpoints is the source's extraction plan for this attempt.
	// SetSourceCheckpoints replaces it once the plan is known.
	SourceCheckpoints map[string]filament.Checkpoint
}

// FunctionBatch sizes and parallelizes alchemy calls; zero fields take the defaults.
type FunctionBatch struct {
	MaxBytes    int64
	MaxInFlight int
}

// AuditConfig enables row-lineage materialization for a run. The run ID comes
// from Config.Run; CDC adds operation, source-position, and sequence fields.
type AuditConfig struct {
	RunStartedAt time.Time
	CDC          bool
	CDCAppend    bool
}

// Pipeline owns the channel-based extraction loop. Construct with New, launch
// with Start, feed via Records, signal end-of-input with CloseIngest, and block
// for completion with Wait.
type Pipeline struct {
	messagePolicy    schemadrift.Policy
	messageSchemas   map[string]schemadrift.MessageLayout
	prepareSchema    func(context.Context, string, rowmodel.Schema) error
	tenant           filament.TenantID
	run              filament.RunID
	sink             filament.Sink
	emit             func(events.Fact)
	writePolicies    map[string]filament.WritePolicy
	opts             arrowbatch.Options
	flushIvl         time.Duration
	writers          int // concurrent sink writers, and concurrent transformers
	log              filament.Logger
	encodedIntegrity bool

	batchCh     chan queuedBatch
	transformCh chan queuedBatch
	stream      *streamInlet
	// knownNew maps the resources whose rows a KnownNewKeys control marked in
	// the open source transaction to its landing. Only the stream's single
	// writer touches it.
	knownNew map[string]string

	registryMu    sync.Mutex
	schemas       map[string]registeredSchema
	builders      map[partKey]*arrowbatch.Builder
	alloc         memory.Allocator
	audit         *AuditConfig
	transform     *transform.Definition
	contracts     transform.Contracts
	functions     transform.FunctionService
	batchMaxBytes int64
	maxInFlight   int

	nextSeq  func() uint64 // monotonic fact sequence for (tenant, run) dedup
	pubMu    sync.Mutex    // serializes publish so concurrent writers emit facts safely
	cancel   context.CancelCauseFunc
	done     chan struct{} // closed on cancel or fatal error; releases blocked builders
	doneCh   sync.Once
	tickStop chan struct{}
	tickDone chan struct{}
	wg       sync.WaitGroup // writer pool; Wait blocks on these
	twg      sync.WaitGroup // transformer pool; the writer channel closes after these
	errVal   atomic.Pointer[error]

	conformance *Conformance

	policy           FailurePolicy
	gateMu           sync.Mutex
	gates            map[string]*resourceGate
	quarantinedCount atomic.Int32
	rowQuarantine    rowQuarantine
}

// New builds a Pipeline from cfg, applying defaults. It does not start goroutines.
func New(cfg Config) *Pipeline {
	var sinkCapabilities filament.SinkCapabilities
	if cfg.Sink != nil {
		sinkCapabilities = cfg.Sink.Spec().Capabilities
	}
	rows := cfg.Options.BatchMaxRows
	if rows <= 0 {
		rows = sinkCapabilities.PreferredBatchRows
	}
	if rows <= 0 {
		rows = defaultBatchRows
	}
	bytes := cfg.Options.BatchMaxBytes
	if bytes <= 0 {
		bytes = sinkCapabilities.PreferredBatchBytes
	}
	if bytes <= 0 {
		bytes = defaultBatchBytes
	}
	ivl := cfg.FlushInterval
	if ivl <= 0 {
		ivl = sinkCapabilities.PreferredFlushInterval
	}
	if ivl <= 0 {
		ivl = defaultFlushInterval
	}
	writers := cfg.Options.SnapshotParallelism
	if writers <= 0 {
		writers = 1 // a single writer (and transformer) preserves batch order
	}
	emit := cfg.Emit
	if emit == nil {
		emit = func(events.Fact) {}
	}
	nextSeq := cfg.NextSeq
	if nextSeq == nil {
		var seq atomic.Uint64
		nextSeq = func() uint64 { return seq.Add(1) }
	}
	return &Pipeline{
		messagePolicy:    cfg.MessageSchemaPolicy,
		messageSchemas:   schemadrift.CloneMessageLayouts(cfg.MessageSchemas),
		prepareSchema:    cfg.PrepareSchema,
		tenant:           cfg.Tenant,
		run:              cfg.Run,
		sink:             cfg.Sink,
		emit:             emit,
		writePolicies:    cfg.WritePolicies,
		opts:             arrowbatch.Options{MaxRows: rows, MaxBytes: bytes, RetainRowKeys: cfg.RowQuarantineLimit > 0},
		flushIvl:         ivl,
		writers:          writers,
		log:              cfg.Log,
		encodedIntegrity: sinkCapabilities.EncodedIntegrity,
		batchCh:          make(chan queuedBatch, 2*writers),
		transformCh:      make(chan queuedBatch, 2*writers),
		schemas:          make(map[string]registeredSchema),
		builders:         make(map[partKey]*arrowbatch.Builder),
		alloc:            cfg.Allocator,
		audit:            cfg.Audit,
		transform:        cfg.Transform,
		contracts:        cfg.Contracts,
		functions:        cfg.Functions,
		batchMaxBytes:    cmp.Or(cfg.FunctionBatch.MaxBytes, defaultBatchMaxBytes),
		maxInFlight:      cmp.Or(cfg.FunctionBatch.MaxInFlight, defaultMaxInFlight),
		nextSeq:          nextSeq,
		done:             make(chan struct{}),
		tickStop:         make(chan struct{}),
		tickDone:         make(chan struct{}),
		conformance:      cfg.Conformance,
		policy:           cfg.Failures,
		gates:            make(map[string]*resourceGate),
		rowQuarantine: rowQuarantine{
			limit: cfg.RowQuarantineLimit, checkpoints: cfg.SourceCheckpoints,
		},
	}
}

// Records returns the inlet a Source opens its row writers on. Safe to call
// before Start.
func (p *Pipeline) Records() arrowbatch.Inlet {
	if p.stream != nil {
		return p.stream
	}
	if p.policy.Isolate {
		return isolatingInlet{&inlet{p: p}}
	}
	return &inlet{p: p}
}

// SetSourceCheckpoints sets the source's extraction plan for this attempt,
// which row quarantine reads to place a row in its shard. Call before Start.
func (p *Pipeline) SetSourceCheckpoints(checkpoints map[string]filament.Checkpoint) {
	p.rowQuarantine.checkpoints = checkpoints
}

// Start launches the flush timer and the transformer and writer pools. The ctx
// governs them; cancel it to stop the pipeline. With parallelism > 1 the Sink's
// Apply is called concurrently (one batch per writer), so a parallel run requires
// a Sink whose Apply is concurrent-safe.
func (p *Pipeline) Start(ctx context.Context) {
	ctx, p.cancel = context.WithCancelCause(ctx)
	// Cancellation must also release the inlet, or a Source blocked on a full
	// batch channel deadlocks the run.
	go func() {
		<-ctx.Done()
		p.doneCh.Do(func() { close(p.done) })
	}()
	go p.ticker(ctx)
	if p.contracts != nil {
		p.twg.Add(1)
		go p.packer(ctx)
	} else {
		p.twg.Add(p.writers)
		for range p.writers {
			go p.transformer(ctx)
		}
	}
	// Transformers and bypass slots both feed the writer channel; it closes once
	// the transform channel has drained, which CloseIngest triggers after every
	// bypass slot has flushed.
	go func() {
		p.twg.Wait()
		close(p.batchCh)
	}()
	p.wg.Add(p.writers)
	for range p.writers {
		go p.writer(ctx)
	}
}

// ticker asks every builder to flush each interval, so a slow source's partial
// chunks still move.
func (p *Pipeline) ticker(ctx context.Context) {
	defer close(p.tickDone)
	t := time.NewTicker(p.flushIvl)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			p.registryMu.Lock()
			p.requestFlushes()
			p.registryMu.Unlock()
		case <-p.tickStop:
			return
		case <-ctx.Done():
			return
		}
	}
}

// requestFlushes runs under registryMu. Reshaping has no output-to-input row
// mapping, so quarantine IDs for this output depend on the input batch boundary.
func (p *Pipeline) requestFlushes() {
	for key, b := range p.builders {
		if plan := p.schemas[key.resource].plan; p.rowQuarantine.limit > 0 && plan != nil && plan.Reshapes() {
			continue
		}
		b.RequestFlush()
	}
}

// CloseIngest signals that the Source has finished pushing; extractErr is what
// Extract returned. Call exactly once, after Extract returns. A clean finish
// flushes every builder's remaining rows; a failed one discards them, since the
// source may have stopped inside a row.
func (p *Pipeline) CloseIngest(extractErr error) {
	if p.cancel != nil { // started
		close(p.tickStop)
		<-p.tickDone
	}
	if p.stream != nil {
		p.stream.closed = true
		if extractErr == nil && len(p.stream.transactions) != 0 {
			extractErr = errors.New("pipeline: ingestion closed with an open transaction")
		}
		if extractErr != nil {
			p.setErr(extractErr)
		} else if err := p.stream.flush(); err != nil {
			p.setErr(err)
		}
	}
	if extractErr == nil && p.stream == nil {
		p.registryMu.Lock()
		builders := make([]*arrowbatch.Builder, 0, len(p.builders))
		for key, builder := range p.builders {
			// A quarantined resource's rows are discarded, never flushed.
			if p.gate(key.resource).quarantined() {
				continue
			}
			builders = append(builders, builder)
		}
		p.registryMu.Unlock()
		for _, b := range builders {
			if b.Closed() {
				continue
			}
			if err := b.Flush(); err != nil {
				// Quarantined between the snapshot and this flush: the
				// resource is already failed alone, not the run.
				if errors.Is(err, filament.ErrResourceQuarantined) {
					continue
				}
				p.setErr(err)
				break
			}
		}
	}
	p.registryMu.Lock()
	for _, b := range p.builders {
		_ = b.Close()
	}
	p.registryMu.Unlock()
	close(p.transformCh)
	if p.cancel == nil { // never started: no transformer will close the writer channel
		close(p.batchCh)
	}
}

// Wait blocks until the writer pool exits (which happens after CloseIngest closes
// the batch channel and it drains), releases the pipeline context, and returns the
// first fatal error.
func (p *Pipeline) Wait() error {
	p.wg.Wait()
	p.cancel(nil)
	return p.Err()
}

// Err returns the pipeline's fatal error, if any.
func (p *Pipeline) Err() error {
	if ep := p.errVal.Load(); ep != nil {
		return *ep
	}
	return nil
}

// setErr records the first fatal error, signals the inlet, and cancels the
// loop with that error as the context cause. Outside the serial stream path,
// only the arbiter (report) calls it.
func (p *Pipeline) setErr(err error) {
	p.errVal.CompareAndSwap(nil, &err)
	p.doneCh.Do(func() { close(p.done) })
	if p.cancel != nil {
		p.cancel(err)
	}
}

// publish stamps a fact with the run identity and a monotonic sequence, then
// hands it to the emit callback. It holds pubMu so concurrent writers (and the
// builders) sequence and emit facts without racing the emit callback or the seq.
func (p *Pipeline) publish(f events.Fact) {
	p.pubMu.Lock()
	defer p.pubMu.Unlock()
	f.Tenant = p.tenant
	f.Run = p.run
	f.Seq = p.nextSeq()
	f.At = time.Now()
	p.emit(f)
}
