package firestore

// Incremental reads use a timestamp field the application writes on every
// change, followed by the document ID. Firestore cannot filter on a document's
// own update time, so the field lives in the document data. The compound key
// keeps documents sharing a timestamp deterministic across pages and batches.
// The first run captures the current high watermark and backfills the whole
// collection by document ID. The tracker then promotes the backfill to that
// watermark, and later runs read forward from it.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
)

// cursorTypes are the checkpoint types of an incremental key: the cursor
// timestamp, then the document ID.
var cursorTypes = []string{"timestamp", "string"}

// PlanIncremental keeps a matching previous plan, and otherwise lays out a
// resumable backfill that promotes to the current high watermark.
func (s *Source) PlanIncremental(ctx context.Context, resources []string, prev map[string]filament.Checkpoint, cursors map[string]filament.ResourceCursorConfig) (map[string]filament.Checkpoint, error) {
	if s.client == nil {
		return nil, errors.New("firestore source: not configured")
	}
	if s.lookbacks == nil {
		s.lookbacks = map[string]time.Duration{}
	}
	plans := make(map[string]filament.Checkpoint, len(resources))
	for _, resource := range resources {
		config := cursors[resource]
		if config.LookbackSeconds < 0 {
			return nil, fmt.Errorf("firestore source: incremental %q lookback must be non-negative", resource)
		}
		s.lookbacks[resource] = time.Duration(config.LookbackSeconds) * time.Second

		field := config.Field
		if field == "" {
			var err error
			if field, err = s.recommendedCursor(ctx, resource); err != nil {
				return nil, err
			}
		}
		cols := []string{field, colDocumentID}

		if old, ok := checkpoint.ParseKeyset(prev[resource]); ok {
			if old.Mode == checkpoint.ModeIncremental && slices.Equal(old.Cols, cols) && len(old.Shards) == 1 {
				plans[resource] = old.ToCheckpoint(resource)
				continue
			}
			if old.Mode == checkpoint.ModeIncrementalBackfill && isOwnLayout(old) {
				if promoted, valid := checkpoint.PromoteIncrementalBackfill(prev[resource]); valid {
					if target, _ := checkpoint.ParseKeyset(promoted); slices.Equal(target.Cols, cols) {
						plans[resource] = old.ToCheckpoint(resource)
						continue
					}
				}
			}
		}

		start, err := s.highWatermark(ctx, resource, field)
		if err != nil {
			return nil, err
		}
		backfill := checkpoint.AsIncrementalBackfill(
			freshKeyset(), cols, cursorTypes, start, int(config.LookbackSeconds),
		)
		plans[resource] = backfill.ToCheckpoint(resource)
	}
	return plans, nil
}

// highWatermark returns the greatest (cursor, document ID) in a collection, or
// nil when no document holds a timestamp in field.
func (s *Source) highWatermark(ctx context.Context, resource, field string) ([]string, error) {
	path := firestore.FieldPath{field}
	docs, err := s.client.Collection(resource).
		WherePath(path, ">=", minTimestamp).
		OrderByPath(path, firestore.Desc).
		OrderBy(firestore.DocumentID, firestore.Desc).
		Limit(1).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore source: incremental %q high watermark: %w", resource, err)
	}
	if len(docs) == 0 {
		return nil, nil
	}
	ts, err := cursorValue(docs[0].Data(), field)
	if err != nil {
		return nil, fmt.Errorf("firestore source: incremental %q: %w", resource, err)
	}
	return []string{formatCursor(ts), docs[0].Ref.ID}, nil
}

// readIncremental writes documents after the plan's watermark, up to the high
// watermark captured when the read starts, and returns how many it wrote.
func (s *Source) readIncremental(ctx context.Context, sink arrowbatch.Inlet, resource string, ks checkpoint.KeysetCheckpoint, limit int) (int, error) {
	if len(ks.Cols) != 2 || ks.Cols[1] != colDocumentID || len(ks.Shards) != 1 {
		return 0, fmt.Errorf("firestore source: incremental %q has no valid checkpoint plan", resource)
	}
	field := ks.Cols[0]
	w, err := sink.Builder(resource, 0, schema(resource))
	if err != nil {
		return 0, err
	}
	high, err := s.highWatermark(ctx, resource, field)
	if err != nil || high == nil {
		return 0, err
	}
	highTS, err := parseCursor(high[0])
	if err != nil {
		return 0, err
	}

	path := firestore.FieldPath{field}
	lowTS, after := minTimestamp, []any(nil)
	if key := ks.Shards[0].Key; len(key) == 2 {
		if lowTS, err = parseCursor(key[0]); err != nil {
			return 0, fmt.Errorf("firestore source: incremental %q: %w", resource, err)
		}
		if lookback := s.lookbacks[resource]; lookback > 0 {
			// Re-read the window from the rewound timestamp inclusive.
			lowTS = lowTS.Add(-lookback)
		} else {
			after = []any{lowTS, key[1]}
		}
	} else if len(key) != 0 {
		return 0, fmt.Errorf("firestore source: incremental %q checkpoint key must be a cursor and a document ID", resource)
	}

	base := s.client.Collection(resource).
		WherePath(path, ">=", lowTS).
		OrderByPath(path, firestore.Asc).
		OrderBy(firestore.DocumentID, firestore.Asc).
		EndAt(highTS, high[1])
	var (
		last    *firestore.DocumentSnapshot
		written int
	)
	for {
		size := pageSize
		if limit > 0 && limit-written < size {
			size = limit - written
		}
		q := base.Limit(size)
		switch {
		case last != nil:
			q = q.StartAfter(last)
		case after != nil:
			q = q.StartAfter(after...)
		}
		docs, err := q.Documents(ctx).GetAll()
		if err != nil {
			return written, fmt.Errorf("firestore source: incremental %q: %w", resource, err)
		}
		for _, doc := range docs {
			if err := ctx.Err(); err != nil {
				return written, err
			}
			fields := doc.Data()
			ts, err := cursorValue(fields, field)
			if err != nil {
				return written, fmt.Errorf("firestore source: incremental %q document %s: %w", resource, doc.Ref.ID, err)
			}
			if err := writeDocument(w, doc, fields, []string{formatCursor(ts), doc.Ref.ID}); err != nil {
				return written, fmt.Errorf("firestore source: collection %q: %w", resource, err)
			}
			written++
		}
		if len(docs) < size || (limit > 0 && written >= limit) {
			return written, nil
		}
		last = docs[len(docs)-1]
	}
}

// cursorValue reads a top-level timestamp field.
func cursorValue(fields map[string]any, field string) (time.Time, error) {
	ts, ok := fields[field].(time.Time)
	if !ok {
		return time.Time{}, fmt.Errorf("cursor field %q is not a timestamp", field)
	}
	return ts, nil
}
