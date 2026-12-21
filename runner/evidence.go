package runner

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/streamproof"
	"github.com/galaxy-io/filament/streamkit"
)

// beginEpoch resumes the sink from the evidence certified so far and starts
// the epoch's write.
func beginEpoch(ctx context.Context, spec filament.RunSpec, dst filament.Sink, evidence *attemptEvidence, repeats map[string]bool) error {
	if err := resumeEvidence(ctx, dst, destinationEvidence(spec, evidence.certified, repeats, evidence.thisAttempt)); err != nil {
		return err
	}
	return dst.Begin(ctx)
}

// replayRepeats reports, for each of the run's resources, whether a replay
// from the attempt's starting state delivers the same rows in the same order.
// That takes a source with strict global order, a stream with certified
// positions, and a resource that was an active member with no unfinished
// baseline. A replayed baseline window can hold fewer rows than the one it
// replays.
func replayRepeats(source filament.ConnectorSpec, state filament.StreamState, resources []string) map[string]bool {
	out := make(map[string]bool, len(resources))
	if source.Stream == nil || !slices.Contains(source.Stream.Ordering, filament.OrderingGlobalStrict) || len(state.CommittedPositions) == 0 {
		return out
	}
	for _, resource := range resources {
		active := state.Membership[resource] == filament.ReplicationStreamResourceActive
		out[resource] = active && !streamkit.BaselineUnfinished(state.CommittedPositions, resource)
	}
	return out
}

// epochReceipts lists the epoch's per-resource totals with the evidence the
// sink reports for the coming Commit.
func epochReceipts(spec filament.RunSpec, dst filament.Sink, resources map[string]streamproof.ResourceTotals) ([]filament.EpochReceipt, error) {
	receipts := make([]filament.EpochReceipt, 0, len(resources))
	for resource, total := range resources {
		receipts = append(receipts, filament.EpochReceipt{Resource: resource, Rows: total.Rows, Bytes: total.Bytes})
	}
	if err := attachEvidence(spec, dst, receipts); err != nil {
		return nil, err
	}
	return receipts, nil
}

// attemptEvidence is the evidence certified so far in an attempt, keyed by
// source resource, and which resources the attempt certified itself.
type attemptEvidence struct {
	certified   map[string]filament.ReceiptEvidence
	thisAttempt map[string]bool
}

func newAttemptEvidence(stored map[string]filament.ReceiptEvidence) *attemptEvidence {
	return &attemptEvidence{certified: filament.MergeEvidence(stored, nil), thisAttempt: map[string]bool{}}
}

// certify applies the receipts of an epoch this attempt certified.
func (e *attemptEvidence) certify(receipts []filament.EpochReceipt) {
	e.certified = filament.MergeEvidence(e.certified, receipts)
	for _, receipt := range receipts {
		e.thisAttempt[receipt.Resource] = receipt.Evidence != nil
	}
}

// destinationEvidence keys the certified evidence of the run's resources by the
// destination names the sink sees, each with whether its replay repeats and
// whether this attempt certified it. Evidence of a resource the run no longer
// writes stays in the store and is not handed over.
func destinationEvidence(spec filament.RunSpec, certified map[string]filament.ReceiptEvidence, repeats, thisAttempt map[string]bool) map[string]filament.ResumedEvidence {
	out := make(map[string]filament.ResumedEvidence, len(certified))
	for _, resource := range spec.Resources {
		if evidence, ok := certified[resource]; ok {
			out[destinationOf(spec, resource)] = filament.ResumedEvidence{Evidence: *evidence.Clone(), Repeats: repeats[resource], ThisAttempt: thisAttempt[resource]}
		}
	}
	return out
}

// cloneResumed copies resumed evidence so its holder owns the payloads.
func cloneResumed(resumed map[string]filament.ResumedEvidence) map[string]filament.ResumedEvidence {
	out := maps.Clone(resumed)
	if out == nil {
		out = map[string]filament.ResumedEvidence{}
	}
	for destination, r := range out {
		r.Evidence = *r.Evidence.Clone()
		out[destination] = r
	}
	return out
}

// resumeEvidence hands certified evidence to a sink that keeps evidence. The
// boundary sink holds it for every instance it opens, whatever the current one
// keeps.
func resumeEvidence(ctx context.Context, sink filament.Sink, resumed map[string]filament.ResumedEvidence) error {
	if boundary, ok := sink.(interface {
		holdEvidence(context.Context, map[string]filament.ResumedEvidence) error
	}); ok {
		return boundary.holdEvidence(ctx, resumed)
	}
	evidenceSink, ok := keepsEvidence(sink)
	if !ok {
		return nil
	}
	return evidenceSink.ResumeEvidence(ctx, cloneResumed(resumed))
}

// keepsEvidence returns the evidence contract of an open sink that keeps
// evidence for this write.
func keepsEvidence(sink filament.Sink) (filament.EvidenceSink, bool) {
	evidenceSink, ok := sink.(filament.EvidenceSink)
	if !ok || !evidenceSink.KeepsEvidence() {
		return nil, false
	}
	return evidenceSink, true
}

// maxEvidenceBytes bounds one resource's evidence payload. Every epoch row
// keeps the latest evidence of each resource, so the payload must stay small.
const maxEvidenceBytes = 4 << 10

// evidenceContract returns the evidence contract of a sink that keeps
// evidence for this write. The boundary sink answers for the instance it
// holds, which may not keep any.
func evidenceContract(sink filament.Sink) (filament.EvidenceSink, bool) {
	if boundary, ok := sink.(interface {
		evidenceContract() (filament.EvidenceSink, bool)
	}); ok {
		return boundary.evidenceContract()
	}
	return keepsEvidence(sink)
}

// attachEvidence asks the sink what the coming Commit makes durable and binds
// it to the receipts of the resources the epoch wrote. A sink that keeps
// evidence must report one entry for each of them and nothing else, so certified
// evidence never lags a destination the epoch moved.
func attachEvidence(spec filament.RunSpec, sink filament.Sink, receipts []filament.EpochReceipt) error {
	evidenceSink, ok := evidenceContract(sink)
	if !ok {
		return nil
	}
	evidence, err := evidenceSink.Evidence()
	if err != nil {
		return fmt.Errorf("sink evidence: %w", err)
	}
	written := make(map[string]int, len(receipts))
	for i := range receipts {
		written[destinationOf(spec, receipts[i].Resource)] = i
	}
	for destination := range evidence {
		if _, ok := written[destination]; !ok {
			return fmt.Errorf("sink evidence for %s: the epoch did not write it", destination)
		}
	}
	for destination, i := range written {
		e, ok := evidence[destination]
		if !ok {
			return fmt.Errorf("sink evidence: none for %s, which the epoch wrote", destination)
		}
		if err := e.Validate(); err != nil {
			return fmt.Errorf("sink evidence for %s: %w", destination, err)
		}
		if len(e.Payload) > maxEvidenceBytes {
			return fmt.Errorf("sink evidence for %s: payload of %d bytes exceeds %d", destination, len(e.Payload), maxEvidenceBytes)
		}
		receipts[i].Evidence = e.Clone()
	}
	return nil
}
