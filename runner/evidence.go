package runner

import (
	"context"
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/streamproof"
)

// beginEpoch resumes the sink from the evidence certified so far and starts
// the epoch's write.
func beginEpoch(ctx context.Context, spec filament.RunSpec, dst filament.Sink, certified map[string]filament.ReceiptEvidence) error {
	if err := resumeEvidence(ctx, dst, destinationEvidence(spec, certified)); err != nil {
		return err
	}
	return dst.Begin(ctx)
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

// destinationEvidence keys the certified evidence of the run's resources by the
// destination names the sink sees. Evidence of a resource the run no longer
// writes stays in the store and is not handed over.
func destinationEvidence(spec filament.RunSpec, certified map[string]filament.ReceiptEvidence) map[string]filament.ReceiptEvidence {
	out := make(map[string]filament.ReceiptEvidence, len(certified))
	for _, resource := range spec.Resources {
		if evidence, ok := certified[resource]; ok {
			out[destinationOf(spec, resource)] = *evidence.Clone()
		}
	}
	return out
}

// resumeEvidence hands certified evidence to a sink with the evidence contract.
func resumeEvidence(ctx context.Context, sink filament.Sink, certified map[string]filament.ReceiptEvidence) error {
	evidenceSink, ok := sink.(filament.EvidenceSink)
	if !ok {
		return nil
	}
	return evidenceSink.ResumeEvidence(ctx, filament.MergeEvidence(certified, nil))
}

// maxEvidenceBytes bounds one resource's evidence payload. Every epoch row
// keeps the latest evidence of each resource, so the payload must stay small.
const maxEvidenceBytes = 4 << 10

// evidenceContract returns the sink's evidence contract. The boundary sink
// answers for the instance it holds, which may not have one.
func evidenceContract(sink filament.Sink) (filament.EvidenceSink, bool) {
	if boundary, ok := sink.(interface {
		evidenceContract() (filament.EvidenceSink, bool)
	}); ok {
		return boundary.evidenceContract()
	}
	evidenceSink, ok := sink.(filament.EvidenceSink)
	return evidenceSink, ok
}

// attachEvidence asks the sink what the coming Commit makes durable and binds
// it to the receipts of the resources the epoch wrote. A sink with the contract
// must report one entry for each of them and nothing else, so certified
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
