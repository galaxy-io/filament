package pipeline

import (
	"errors"
	"fmt"
	"sync"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	schemadrift "github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/transform"
)

// ErrPipelineClosed is returned to a builder when it flushes after the pipeline
// has shut down (a fatal write error with no more specific cause).
var ErrPipelineClosed = errors.New("pipeline: closed")

// inlet is the Source's view of the pipeline: a filament.RecordSink that opens
// one arrowbatch.Builder per (resource, part). Each builder's chunks become batches
// on the writer channel; a full channel blocks the source, applying backpressure.
type inlet struct{ p *Pipeline }

type partKey struct {
	resource string
	part     int
}

type schemaPreparation struct {
	once sync.Once
	err  error
}

type registeredSchema struct {
	model rowmodel.Schema
	// output is the layout the writers hand the sink: model, or the plan's
	// result shaped the same way when the resource is transformed.
	output      rowmodel.Schema
	preparation *schemaPreparation
	arrow       *arrow.Schema
	plan        *transform.Plan // nil → the resource bypasses the transformer pool
	conform     *conform.Plan   // nil → the run has no conformance stage
}

// landed is the schema the sink sees: the model, fitted to its types.
func (r registeredSchema) landed() rowmodel.Schema {
	if r.conform == nil {
		return r.output.Clone()
	}
	return r.conform.Schema()
}

var _ arrowbatch.Inlet = (*inlet)(nil)

// Builder opens the row writer for one (resource, part). Safe to call from
// multiple goroutines.
func (in *inlet) Builder(resource string, part int, supplied rowmodel.Schema) (arrowbatch.RowWriter, error) {
	p := in.p
	key := partKey{resource: resource, part: part}
	gate := p.gate(resource)
	// Only a source that stops quarantined resources is told. Any other
	// source gets a working builder whose chunks are dropped at send.
	if p.policy.SourceStopsQuarantined {
		if err := gate.failure(); err != nil {
			return nil, err
		}
	}
	p.registryMu.Lock()
	defer p.registryMu.Unlock()
	if err := rowmodel.ValidateReservedFields(supplied); err != nil {
		return nil, fmt.Errorf("pipeline: %w", err)
	}
	schema := supplied.Clone()
	if schema.Resource == "" {
		schema.Resource = resource
	} else if schema.Resource != resource {
		return nil, fmt.Errorf("pipeline: schema resource %q does not match builder resource %q", schema.Resource, resource)
	}
	// The plan compiles against the source layout before CDC and audit
	// shaping, the same schema validation and ensureSchema compile against.
	layout := schema
	schema, err := p.shape(schema)
	if err != nil {
		return nil, err
	}
	want := arrowbatch.Schema(schema)
	registered, ok := p.schemas[resource]
	if ok {
		if !registered.model.Equal(schema) {
			return nil, schemaChanged(resource)
		}
		want = registered.arrow
	} else {
		plan, err := p.planFor(resource, layout)
		if err != nil {
			return nil, err
		}
		output := schema
		if plan != nil {
			if output, err = p.shape(plan.Schema()); err != nil {
				return nil, err
			}
		}
		fitted, err := p.conformFor(resource, output, layout, plan)
		if err != nil {
			return nil, err
		}
		registered = registeredSchema{model: schema, output: output, arrow: want, preparation: &schemaPreparation{}, plan: plan, conform: fitted}
		p.schemas[resource] = registered
	}
	if _, exists := p.builders[key]; exists {
		return nil, fmt.Errorf("pipeline: builder already open for %q part %d", resource, part)
	}
	out := p.batchCh
	// A stream keeps one order across resources, so with any transform every
	// batch takes the transform stage, planned or not, and none overtakes another.
	if registered.plan != nil || (p.stream != nil && p.transform != nil) {
		out = p.transformCh
	}
	b := arrowbatch.NewBuilder(want, p.alloc, p.opts, &slot{
		p: p, out: out, resource: resource, part: part, gate: gate,
		checkpointStart: p.rowQuarantine.checkpointStart(resource, part),
	})
	p.builders[key] = b
	if p.audit == nil {
		return b, nil
	}
	return &auditWriter{RowWriter: b, run: p.run, audit: *p.audit}, nil
}

// shape adds CDC history and run lineage to a source or transformed layout,
// the shape every batch of the resource is written in.
func (p *Pipeline) shape(schema rowmodel.Schema) (rowmodel.Schema, error) {
	if p.audit == nil {
		return schema, nil
	}
	if p.audit.CDCAppend {
		schema = rowmodel.AsCDCAppendHistory(schema)
	}
	schema, err := rowmodel.WithAuditFields(schema, p.audit.CDC)
	if err != nil {
		return rowmodel.Schema{}, fmt.Errorf("pipeline: %w", err)
	}
	return schema, nil
}

func schemaChanged(resource string) error {
	return &schemadrift.BlockError{Resource: resource, Reasons: []string{"source schema changed within the running pipeline"}}
}

// auditWriter appends run lineage after the source has supplied its own fields.
type auditWriter struct {
	arrowbatch.RowWriter
	run   filament.RunID
	audit AuditConfig
}

func (w *auditWriter) EndRow(meta rowmodel.Meta) error {
	w.String(string(w.run))
	w.Timestamp(w.audit.RunStartedAt.UnixMicro())
	if w.audit.CDC {
		w.String(filament.OperationName(meta.Op))
		if meta.LSN == "" {
			w.Null()
			w.Null()
		} else {
			w.String(meta.LSN)
			w.Int64(int64(meta.Seq)) //nolint:gosec // stream sequence is persisted as int64 elsewhere
		}
	}
	return w.RowWriter.EndRow(meta)
}

// slot receives one builder's chunks: it sequences them per (resource, part),
// derives the checkpoint delta from the last row's meta, and queues the batch on
// out, the transform or writer channel chosen when the builder opened. Markers
// take the same channel as rows so a part's completion never overtakes its data.
type slot struct {
	p               *Pipeline
	out             chan queuedBatch
	resource        string
	part            int
	seq             uint64
	gate            *resourceGate
	checkpointStart []string
}

var _ arrowbatch.Receiver = (*slot)(nil)

func (s *slot) Chunk(b *arrowbatch.Batch) error {
	if b.HasPartialUpdates() {
		if s.p.stream == nil || s.p.transforms(s.resource) {
			return fmt.Errorf("pipeline: partial updates require an untransformed stream for %q", s.resource)
		}
		policy, err := s.p.policyFor(s.resource)
		if err != nil {
			return err
		}
		if !s.p.sink.Spec().Capabilities.SupportsPartialUpdates(policy.Capability.Mode) {
			return fmt.Errorf("pipeline: destination cannot preserve unchanged fields for %q", s.resource)
		}
	}
	seq := s.seq
	s.seq++
	rows := int64(b.NumRows())
	nbytes := b.Bytes()
	b.Resource = s.resource
	b.Part = s.part
	b.Seq = seq
	b.CheckpointStart = s.checkpointStart
	// Capture the next interval before sending releases ownership of b.
	var nextStart []string
	if s.p.rowQuarantine.limit > 0 {
		nextStart = quarantineCursor(b.Last.Key)
	}
	if s.p.stream == nil {
		b.Cursor = cursorOf(s.resource, s.part, b.Last, int(rows))
	}
	if err := s.send(b); err != nil {
		if errors.Is(err, errDropped) {
			return nil
		}
		return err
	}
	if nextStart != nil {
		s.checkpointStart = nextStart
	}
	s.p.publish(events.NewFact(events.BatchBuffered, events.Envelope{Resource: s.resource},
		events.BatchBufferedEvent{Records: rows, Bytes: nbytes}))
	return nil
}

// Drained queues the part's completion marker (no rows): an opaque incremental
// key (promoted only at run commit), a change stream's final
// position, persisted even when the run wrote nothing so the next run resumes from
// here, or a coarse (bitmap/ctid) part's total row count, which the tracker matches
// against acked rows before flagging the part complete.
func (s *slot) Drained(meta filament.RowMeta, total int) error {
	var cursor *filament.CheckpointData
	switch {
	case meta.LSN != "":
		cursor = checkpoint.NewStreamDelta(s.resource, meta.LSN, meta.Seq)
	case len(meta.Key) > 0:
		cursor = checkpoint.NewShardDelta(s.resource, s.part, meta.Key)
	default:
		cursor = checkpoint.NewCoarseDone(s.resource, s.part, total)
	}
	b := arrowbatch.NewMarker()
	b.Resource, b.Part, b.Cursor = s.resource, s.part, cursor
	if err := s.send(b); err != nil {
		if errors.Is(err, errDropped) {
			return nil
		}
		b.Release()
		return err
	}
	if s.p.rowQuarantine.limit > 0 && len(meta.Key) > 0 && meta.LSN == "" {
		s.checkpointStart = quarantineCursor(meta.Key)
	}
	return nil
}

// send queues a batch, blocking on backpressure. It returns the pipeline error
// (or ErrPipelineClosed) once the writer has given up, so a Source stops
// extracting instead of spinning against a dead pipeline.
func (s *slot) send(b *arrowbatch.Batch) error {
	var epoch *filament.EpochRef
	if s.p.stream != nil && s.p.stream.epoch != nil {
		ref := *s.p.stream.epoch
		epoch = &ref
	}
	err := s.p.send(s.out, queuedBatch{batch: b, epoch: epoch, gate: s.gate})
	if err != nil && !s.p.policy.SourceStopsQuarantined && errors.Is(err, filament.ErrResourceQuarantined) {
		// The source would treat the error as fatal: take ownership, drop the
		// batch, and let the builder carry on as if it had been queued.
		b.Release()
		return errDropped
	}
	return err
}

// send queues item on ch, blocking on backpressure, until the pipeline gives up
// or the item's resource is quarantined. A quarantined resource's builder gets
// a *filament.ResourceError and stops; every other resource keeps sending.
func (p *Pipeline) send(ch chan queuedBatch, item queuedBatch) error {
	var quarantined <-chan struct{} // nil for controls: blocks forever
	if item.gate != nil {
		quarantined = item.gate.done
		if err := item.gate.failure(); err != nil {
			return p.quarantineErr(err)
		}
	}
	select {
	case ch <- item:
		return nil
	case <-p.done:
		if err := p.Err(); err != nil {
			return err
		}
		return ErrPipelineClosed
	case <-quarantined:
		return p.quarantineErr(item.gate.failure())
	}
}

// quarantineErr is the error a send to a quarantined resource returns. A run
// already stopping wins over the quarantine: otherwise a source that does not
// stop quarantined resources would have every batch dropped as success and
// keep reading long after the run failed, for example past MaxFailedResources.
func (p *Pipeline) quarantineErr(quarantined error) error {
	if fatal := p.Err(); fatal != nil {
		return fatal
	}
	return quarantined
}

// cursorOf builds the per-shard checkpoint delta from a flushed chunk's last row. A
// change stream (LSN) carries the last row's stream position. A bitmap (Coarse) read
// has no key cursor, so the delta is an ack of this chunk's row count, which the
// tracker sums toward the shard's expected total. A keyset read carries the last
// row's key. A plain ctid read carries neither → nil.
func cursorOf(resource string, part int, last filament.RowMeta, rows int) *filament.CheckpointData {
	if last.LSN != "" {
		return checkpoint.NewStreamDelta(resource, last.LSN, last.Seq)
	}
	if last.Coarse {
		return checkpoint.NewCoarseAck(resource, part, rows)
	}
	if last.Key == nil {
		return nil
	}
	return checkpoint.NewShardDelta(resource, part, last.Key)
}
