package pipeline

import (
	"cmp"
	"context"
	"fmt"
	"runtime/debug"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/telemetry"
)

// writer drains batches, computes the read-side CRC over the batch, writes it to
// the Sink, and compares that read CRC against the Sink's write-side CRC.
// This double check is _mostly_ free in terms of allocs/processing and is an added layer
// of defense against bitflips during processing.
func (p *Pipeline) writer(ctx context.Context) {
	defer p.wg.Done()

	for item := range p.batchCh {
		b := item.batch
		if p.stream != nil && ctx.Err() != nil {
			p.setErr(ctx.Err())
		}
		// Once any writer fails, the source is stopped but already queued batches
		// still belong to the pipeline. Drain and release them without calling the
		// sink so every successful ownership transfer has a terminal Release.
		// A quarantined resource's queued batches are released the same way,
		// while every other resource keeps flowing through this writer.
		if p.Err() != nil || item.gate.quarantined() {
			p.reject(b, p.dropCause(item.gate))
			b.Release()
			continue
		}
		if b.Control != nil {
			p.completeControl(ctx, b, item.complete)
			continue
		}
		p.processBatch(ctx, b, item.epoch, item.gate)
	}
}

// completeControl applies a control and answers the barrier waiting on it. The
// barrier returns a failure from the pipeline's own error. A sink that panics
// fails the run, not the worker, as it does in processBatch.
func (p *Pipeline) completeControl(ctx context.Context, b *arrowbatch.Batch, complete chan<- BarrierReceipt) {
	defer b.Release()
	defer func() {
		if r := recover(); r != nil {
			p.setErr(sinkWriteError(fmt.Errorf("control for %s seq %d panicked: %v\n%s", b.Control.Resource, b.Seq, r, debug.Stack())))
		}
	}()
	if err := p.applyControl(ctx, *b.Control); err != nil {
		p.setErr(err)
		return
	}
	complete <- BarrierReceipt{Sequence: b.Seq, Boundary: b.Control.Clone()}
}

// applyControl carries a source's baseline controls to a BaselineSink, in
// order with the batches around them. Another sink merges the rows, which is
// always correct, and keeps what it holds.
func (p *Pipeline) applyControl(ctx context.Context, c rowmodel.Control) error {
	sink, ok := p.sink.(filament.BaselineSink)
	if !ok {
		return nil
	}
	switch c.Kind {
	case rowmodel.KnownNewKeys:
		p.markKnownNew(c)
	case rowmodel.Truncate:
		return p.truncate(ctx, sink, c.Resource)
	case rowmodel.TxnEnd:
		clear(p.knownNew)
	}
	return nil
}

// markKnownNew records a KnownNewKeys control until its transaction ends. A
// transform may rewrite a resource's keys, so the source's claim about them
// does not hold for what reaches the sink.
func (p *Pipeline) markKnownNew(c rowmodel.Control) {
	if p.transforms(c.Resource) {
		return
	}
	if p.knownNew == nil {
		p.knownNew = make(map[string]string)
	}
	p.knownNew[c.Resource] = c.Landing
}

// truncate empties resource's destination. An append destination keeps what it
// holds: it is a history, and a baseline read again adds to it.
func (p *Pipeline) truncate(ctx context.Context, sink filament.BaselineSink, resource string) error {
	policy, err := p.policyFor(resource)
	if err != nil {
		return err
	}
	if policy.Capability.Mode == filament.WriteAppend {
		return nil
	}
	if err := sink.Truncate(ctx, cmp.Or(policy.DestinationResource, resource)); err != nil {
		return sinkWriteError(fmt.Errorf("truncate %s: %w", resource, err))
	}
	return nil
}

func (p *Pipeline) processBatch(ctx context.Context, b *arrowbatch.Batch, epoch *filament.EpochRef, gate *resourceGate) (ok bool) {
	// Conformance may replace the batch, so release whichever one is current.
	defer func() { b.Release() }()
	// A sink that panics fails the run, not the worker. A panic is a bug, not a
	// data condition, so it is never scoped to one resource.
	defer func() {
		if r := recover(); r != nil {
			p.drop(b, Failure{Resource: b.Resource, Scope: ScopeSession, Err: sinkWriteError(fmt.Errorf("write %s seq %d panicked: %v\n%s", b.Resource, b.Seq, r, debug.Stack()))})
		}
	}()
	policy, err := p.policyFor(b.Resource)
	if err != nil {
		p.drop(b, Failure{Resource: b.Resource, Scope: ScopeResource, Err: telemetry.WithErrorType(telemetry.ErrorTypeInternal, err)})
		return false
	}
	// A bitmap completion marker carries no rows: publish its want delta (the part's
	// expected ack total) and skip the sink write entirely.
	if b.Drained {
		p.publish(events.NewFact(events.BatchWritten, events.Envelope{Resource: b.Resource},
			events.BatchWrittenEvent{Checkpoint: b.Cursor, CheckpointPolicy: policy.Checkpoint}))
		return true
	}

	// Fit the batch to the sink's types before anything reads it: the contract
	// check, the read-side CRC and the sink all see the fitted rows.
	if b, ok = p.conformBatch(b, policy.Capability.Mode); !ok {
		return false
	}

	// Validate the negotiated contract before invoking any destination effect.
	if p.stream != nil || p.rowQuarantine.limit > 0 {
		if err := policy.ValidateBatch(b.Resource, b); err != nil {
			p.drop(b, Failure{Resource: b.Resource, Scope: ScopeResource, Err: sinkWriteError(err)})
			return false
		}
	}
	// From here on the sink sees this resource. Mark it applied atomically
	// with the quarantine check, so a resource is never quarantined as
	// "unwritten" while a writer is handing it to the sink.
	if !gate.admit() {
		p.reject(b, p.dropCause(gate))
		return false
	}
	if err := p.prepare(ctx, b.Resource); err != nil {
		p.drop(b, Failure{Resource: b.Resource, Scope: p.classifyApply(err), Err: telemetry.WithErrorType(telemetry.ErrorTypeSchemaMismatch, fmt.Errorf("prepare schema for %s: %w", b.Resource, err))})
		return false
	}
	filtered, err := p.quarantineRows(ctx, b, policy)
	if err != nil {
		p.drop(b, Failure{Resource: b.Resource, Scope: ScopeSession, Err: sinkWriteError(err)})
		return false
	}
	if filtered != nil {
		defer filtered.Release()
		if filtered.NumRows() == 0 {
			p.publish(events.NewFact(events.BatchWritten, events.Envelope{Resource: b.Resource},
				events.BatchWrittenEvent{Checkpoint: b.Cursor, CheckpointPolicy: policy.Checkpoint}))
			return true
		}
	}
	return p.applyBatch(ctx, b, cmp.Or(filtered, b), epoch, policy)
}

func (p *Pipeline) applyBatch(ctx context.Context, original, b *arrowbatch.Batch, epoch *filament.EpochRef, policy filament.WritePolicy) bool {
	readCRC := b.IntegrityCRC()
	opts := filament.ApplyOptions{Policy: policy}
	if p.knownNewKeys(b) {
		opts.KnownNewKeys, opts.Landing = true, p.knownNew[b.Resource]
	}
	receipt, err := p.writeBatch(ctx, b, opts)
	if err != nil {
		p.drop(b, Failure{Resource: b.Resource, Scope: p.classifyApply(err), Err: sinkWriteError(fmt.Errorf("write %s seq %d: %w", b.Resource, b.Seq, err))})
		return false
	}
	if (epoch != nil || original != b) && receipt.Rows != b.NumRows() {
		p.drop(b, Failure{Resource: b.Resource, Scope: ScopeSession, Err: sinkWriteError(fmt.Errorf("write %s seq %d: incomplete sink receipt: rows %d, expected %d", b.Resource, b.Seq, receipt.Rows, b.NumRows()))})
		return false
	}
	if p.encodedIntegrity && receipt.EncodedCRC == nil {
		p.drop(b, Failure{Resource: b.Resource, Scope: ScopeIntegrity, Err: sinkWriteError(fmt.Errorf("write %s seq %d: sink %q requires encoded integrity evidence but returned none", b.Resource, b.Seq, p.sink.Name()))})
		return false
	}

	if receipt.WriteCRC == readCRC {
		if epoch != nil {
			p.stream.epochRows += int64(b.NumRows())
			p.stream.epochBytes += receipt.Bytes
			total := p.stream.epochResources[b.Resource]
			total.Rows += int64(b.NumRows())
			total.Bytes += receipt.Bytes
			p.stream.epochResources[b.Resource] = total
		}
		checkpoint := p.receiptCheckpoint(receipt, b)
		if original != b {
			checkpoint = original.Cursor
		}
		p.publish(events.NewFact(events.BatchWritten, events.Envelope{Resource: b.Resource},
			events.BatchWrittenEvent{
				Records: int64(b.NumRows()), Bytes: receipt.Bytes,
				URI: receipt.URI, CRC: receipt.WriteCRC,
				Checkpoint:       checkpoint,
				CheckpointPolicy: policy.Checkpoint,
			}))
		p.publish(events.NewFact(events.IntegrityVerified, events.Envelope{Resource: b.Resource},
			events.IntegrityVerifiedEvent{CRC: readCRC}))
		if receipt.EncodedCRC != nil {
			p.publish(events.NewFact(events.EncodedIntegrityVerified, events.Envelope{Resource: b.Resource},
				events.EncodedIntegrityVerifiedEvent{CRC: *receipt.EncodedCRC}))
		}
		return true
	}

	if p.log != nil {
		p.log.Warn("chunk divergence",
			filament.Field{Key: "event.name", Value: "pipeline.chunk.divergence"},
			filament.Field{Key: "resource", Value: b.Resource},
			filament.Field{Key: "seq", Value: b.Seq},
			filament.Field{Key: "read_crc", Value: readCRC},
			filament.Field{Key: "write_crc", Value: receipt.WriteCRC},
		)
	}
	p.publish(events.NewFact(events.ChunkDivergence, events.Envelope{Resource: b.Resource},
		events.ChunkDivergenceEvent{CRC: readCRC}))
	p.drop(b, Failure{Resource: b.Resource, Scope: ScopeIntegrity, Err: sinkWriteError(fmt.Errorf("write %s seq %d: CRC divergence: read %08x, write %08x", b.Resource, b.Seq, readCRC, receipt.WriteCRC))})
	return false
}

// prepare materializes a resource's landed schema once, before its first
// Apply, and returns that first result to every later batch.
func (p *Pipeline) prepare(ctx context.Context, resource string) error {
	if p.prepareSchema == nil {
		return nil
	}
	p.registryMu.Lock()
	registered := p.schemas[resource]
	p.registryMu.Unlock()
	registered.preparation.once.Do(func() {
		registered.preparation.err = p.prepareSchema(ctx, resource, registered.landed())
	})
	return registered.preparation.err
}

// knownNewKeys reports whether a batch's rows may land as plain inserts: its
// resource is under a KnownNewKeys control and every row is an insert.
func (p *Pipeline) knownNewKeys(b *arrowbatch.Batch) bool {
	if p.stream == nil || p.knownNew[b.Resource] == "" {
		return false
	}
	for i := range b.NumRows() {
		if b.Op(i) != rowmodel.OpInsert {
			return false
		}
	}
	return true
}

func (p *Pipeline) writeBatch(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	policy := opts.Policy
	destination := policy.DestinationResource
	policy.DestinationResource = ""
	opts.Policy = policy
	if destination == "" || destination == b.Resource {
		return p.sink.Apply(ctx, b, opts)
	}
	b.Rows().Retain()
	output := b.WithRows(b.Rows())
	output.Resource, output.Part, output.Seq = destination, b.Part, b.Seq
	output.Last = b.Last
	if b.Cursor != nil {
		cursor := *b.Cursor
		cursor.ResourceName = destination
		output.Cursor = &cursor
	}
	defer output.Release()
	opts.Policy.Resource = destination
	receipt, err := p.sink.Apply(ctx, output, opts)
	if receipt.Checkpoint != nil {
		checkpoint := *receipt.Checkpoint
		checkpoint.ResourceName = b.Resource
		receipt.Checkpoint = &checkpoint
	}
	return receipt, err
}

func (p *Pipeline) policyFor(resource string) (filament.WritePolicy, error) {
	if p.writePolicies != nil {
		if policy, ok := p.writePolicies[resource]; ok {
			return policy, nil
		}
		if policy, ok := p.writePolicies[""]; ok {
			policy.Resource = resource
			return policy, nil
		}
	}
	return filament.WritePolicy{}, fmt.Errorf("missing write policy for resource %q", resource)
}

func (p *Pipeline) receiptCheckpoint(receipt filament.WriteReceipt, b *arrowbatch.Batch) *filament.CheckpointData {
	if p.stream != nil {
		return nil
	}
	if receipt.Checkpoint != nil {
		return receipt.Checkpoint
	}
	return b.Cursor
}

// sinkWriteError marks a failure to write a batch to the sink.
func sinkWriteError(err error) error {
	return telemetry.WithErrorType(telemetry.ErrorTypeSinkWrite, err)
}
