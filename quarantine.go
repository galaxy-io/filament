package filament

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/galaxy-io/filament/arrowbatch"
)

// QuarantineTable is reserved for the sink's rejected rows.
const QuarantineTable = "_filament_quarantine"

const quarantineLimitField = "max_quarantined_rows_per_resource"

// QuarantineConfigField opts a destination route into bounded row quarantine.
// A zero limit keeps the normal fail-on-bad-row behavior.
func QuarantineConfigField() ConfigField {
	return ConfigField{
		Name: quarantineLimitField, Type: FieldInt, Scope: ScopePipeline, Default: 0,
		Help: "Maximum bad rows to quarantine per resource in a bounded run attempt. Zero fails on the first bad row.",
	}
}

// QuarantineLimit returns the opt-in limit from a sink's pipeline config.
func QuarantineLimit(cfg Config) (int, error) {
	if !cfg.Has(quarantineLimitField) {
		return 0, nil
	}
	maximum := float64(math.MaxInt32)
	switch n := cfg.Raw()[quarantineLimitField].(type) {
	case int:
		if n >= 0 && n <= math.MaxInt32 {
			return n, nil
		}
	case int64:
		if n >= 0 && n <= math.MaxInt32 {
			return int(n), nil
		}
	case float64:
		if n >= 0 && n <= maximum && n == math.Trunc(n) {
			return int(n), nil
		}
	}
	return 0, fmt.Errorf("%s must be an integer from 0 through %d", quarantineLimitField, math.MaxInt32)
}

// RowQuarantineSink detects deterministic per-row value errors before Apply.
// A validation error stops the run. RowRejections must use distinct zero-based
// indices. The destination name is passed separately from the source batch.
// Both methods can run concurrently with Apply for other resources.
type RowQuarantineSink interface {
	ValidateRows(ctx context.Context, destination string, b *arrowbatch.Batch, policy WritePolicy) ([]RowRejection, error)
	// WriteQuarantine upserts entries by ID in the destination quarantine table.
	// It must make them durable before returning for CheckpointAfterBatch (and
	// apply-durable writes), or before Commit succeeds for commit-durable
	// writes. Errors returned to the engine must omit customer row values.
	// The receipt is indexed like entries. True means an ID was newly
	// inserted. A commit-durable sink may return nil to acknowledge staging
	// all entries for the current commit.
	WriteQuarantine(ctx context.Context, entries []QuarantineEntry) ([]bool, error)
}

// RowQuarantineSummarySink reads authoritative counts from a destination
// whose quarantine is durable on Apply. It must be readable before Commit.
// Its counts include earlier attempts and deduplicate entries by the
// destination's quarantine ID. An empty successful result means no entries
// remain for the run. Errors must omit customer row values.
type RowQuarantineSummarySink interface {
	SummarizeQuarantine(ctx context.Context, run RunID) ([]RowQuarantineSummary, error)
}

// RowRejection describes a deterministic destination conversion failure.
// Use static, value-free reasons suitable for metrics and run history.
type RowRejection struct {
	Index   int
	Column  string
	Reason  string
	Message string
}

// RowQuarantineSummary counts committed rejections without their row values.
type RowQuarantineSummary struct {
	Resource string `json:"resource"`
	Reason   string `json:"reason"`
	Records  int64  `json:"records"`
}

// QuarantineEntry contains customer data. It is passed only to the sink.
type QuarantineEntry struct {
	ID        string
	RunID     RunID
	Resource  string
	At        time.Time
	Operation string
	KeyJSON   string
	Column    string
	Reason    string
	Message   string
	RowJSON   string
}
