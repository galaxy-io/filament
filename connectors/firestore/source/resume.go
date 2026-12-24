package firestore

import (
	"context"
	"errors"
	"slices"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
)

// resumeCols names the keyset column. Rows are read in document ID order, and
// each row's RowMeta.Key is its document ID.
var resumeCols = []string{colDocumentID}

// PlanResume lays out one open keyset shard per collection. A previous plan
// with the same layout is kept as is, so its shard key resumes the read after
// the last document the sink committed.
func (s *Source) PlanResume(_ context.Context, resources []string, prev map[string]filament.Checkpoint) (map[string]filament.Checkpoint, error) {
	plans := make(map[string]filament.Checkpoint, len(resources))
	for _, resource := range resources {
		if ks, ok := checkpoint.ParseKeyset(prev[resource]); ok && isOwnLayout(ks) {
			plans[resource] = ks.ToCheckpoint(resource)
			continue
		}
		plans[resource] = freshKeyset().ToCheckpoint(resource)
	}
	return plans, nil
}

// freshKeyset is one open shard over document IDs, read from the start.
func freshKeyset() checkpoint.KeysetCheckpoint {
	return checkpoint.KeysetCheckpoint{
		Mode:   checkpoint.ModeKeyset,
		Cols:   resumeCols,
		Types:  []string{"string"},
		Shards: []checkpoint.KeysetShard{{}},
	}
}

// resumeAfter returns the document ID to continue after, or "" to read from the
// start. A plan this source did not lay out is an error rather than a silent
// full reread.
func resumeAfter(plan filament.Checkpoint) (string, error) {
	if plan == nil {
		return "", nil
	}
	ks, ok := checkpoint.ParseKeyset(plan)
	if !ok || !isOwnLayout(ks) {
		return "", errors.New("checkpoint is not a single-shard document ID keyset")
	}
	key := ks.Shards[0].Key
	switch len(key) {
	case 0:
		return "", nil
	case 1:
		return key[0], nil
	default:
		return "", errors.New("checkpoint key must be one document ID")
	}
}

// isOwnLayout reports a single document ID shard, read for a full resume or
// for an incremental backfill.
func isOwnLayout(ks checkpoint.KeysetCheckpoint) bool {
	return (ks.Mode == checkpoint.ModeKeyset || ks.Mode == checkpoint.ModeIncrementalBackfill) &&
		slices.Equal(ks.Cols, resumeCols) && len(ks.Shards) == 1
}
