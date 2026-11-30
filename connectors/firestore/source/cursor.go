package firestore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

// cursorSampleSize is how many documents CursorColumns reads to find timestamp
// fields. Each sampled document is billed as one read.
const cursorSampleSize = 100

// cursorNamePriority ranks conventional update-time field names, best first.
var cursorNamePriority = []string{
	"updatedAt", "updated_at", "modifiedAt", "modified_at", "lastModified", "last_modified",
	"lastUpdated", "last_updated", "updateTime", "updated", "modified",
}

// minTimestamp is the earliest value Firestore stores. A >= filter on it
// matches every timestamp and nothing of another type.
var minTimestamp = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)

// CursorColumns samples a collection and reports its top-level timestamp
// fields as incremental cursors, recommending a conventional update-time name.
//
// A cursor lives inside the data column rather than in its own column, so it is
// reported with a JSON logical type. That keeps upserts on insertion-order
// versioning, which is correct because incremental rows arrive in cursor order.
func (s *Source) CursorColumns(ctx context.Context, resource string) ([]filament.CursorColumn, error) {
	if s.client == nil {
		return nil, errors.New("firestore source: not configured")
	}
	docs, err := s.client.Collection(resource).Limit(cursorSampleSize).Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore source: sample collection %q: %w", resource, err)
	}
	return cursorColumnsFromSample(sampleTimestampFields(docs), len(docs)), nil
}

// sampleTimestampFields counts, per top-level field, the sampled documents in
// which it holds a timestamp.
func sampleTimestampFields(docs []*firestore.DocumentSnapshot) map[string]int {
	counts := map[string]int{}
	for _, doc := range docs {
		for name, value := range doc.Data() {
			if _, ok := value.(time.Time); ok {
				counts[name]++
			}
		}
	}
	return counts
}

func cursorColumnsFromSample(counts map[string]int, sampled int) []filament.CursorColumn {
	priority := make(map[string]int, len(cursorNamePriority))
	for i, name := range cursorNamePriority {
		priority[name] = i + 1
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)

	out := make([]filament.CursorColumn, 0, len(names))
	best := 0
	for _, name := range names {
		rank := priority[name]
		complete := counts[name] == sampled
		var warnings []string
		if !complete {
			warnings = append(warnings, "Missing or not a timestamp in some sampled documents. Incremental reads skip those documents")
		}
		if rank == 0 {
			warnings = append(warnings, "Use only if this timestamp advances on every create and update")
		}
		out = append(out, filament.CursorColumn{
			SchemaField: rowmodel.Field{
				Name:    name,
				Logical: rowmodel.LogicalJSON,
				Native:  "timestamp",
			},
			Eligible:         true,
			Rank:             rank,
			Configurable:     true,
			SupportsLookback: true,
			Warning:          strings.Join(warnings, ". "),
		})
		if complete && rank > 0 && (best == 0 || rank < best) {
			best = rank
		}
	}
	for i := range out {
		out[i].Recommended = best > 0 && out[i].Rank == best
	}
	return out
}

// recommendedCursor returns the recommended cursor field of a collection.
func (s *Source) recommendedCursor(ctx context.Context, resource string) (string, error) {
	columns, err := s.CursorColumns(ctx, resource)
	if err != nil {
		return "", err
	}
	for _, c := range columns {
		if c.Recommended {
			return c.Name, nil
		}
	}
	return "", fmt.Errorf("firestore source: collection %q has no recommended cursor field; configure the pipeline resource cursor", resource)
}

// formatCursor renders a cursor timestamp for a checkpoint. RFC 3339 with
// nanoseconds round-trips Firestore's microsecond precision exactly.
func formatCursor(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseCursor(value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("checkpoint cursor %q is not a timestamp", value)
	}
	return t, nil
}
