package firestore

import (
	"testing"
	"time"

	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestCursorColumnsFromSample(t *testing.T) {
	cols := cursorColumnsFromSample(map[string]int{
		"updated_at": 10, // conventional, in every sampled document
		"updatedAt":  4,  // better name, but missing from some documents
		"createdAt":  10, // not an update time
	}, 10)

	byName := map[string]int{}
	for i, c := range cols {
		byName[c.Name] = i
		if !c.Eligible || !c.Configurable || !c.SupportsLookback {
			t.Errorf("%s: eligible %v configurable %v lookback %v", c.Name, c.Eligible, c.Configurable, c.SupportsLookback)
		}
		// Upserts must fall back to insertion order, because the cursor is
		// not an output column.
		if c.Logical == rowmodel.LogicalTimestamp || c.Logical == rowmodel.LogicalTimestampTZ {
			t.Errorf("%s: logical type %s would bind a cursor version column", c.Name, c.Logical)
		}
	}
	if len(cols) != 3 {
		t.Fatalf("got %d columns, want 3", len(cols))
	}
	if got := cols[byName["updated_at"]]; !got.Recommended || got.Warning != "" {
		t.Errorf("updated_at: recommended %v warning %q", got.Recommended, got.Warning)
	}
	if got := cols[byName["updatedAt"]]; got.Recommended || got.Warning == "" {
		t.Errorf("updatedAt: recommended %v warning %q; want a warning and no recommendation", got.Recommended, got.Warning)
	}
	if got := cols[byName["createdAt"]]; got.Recommended || got.Warning == "" {
		t.Errorf("createdAt: recommended %v warning %q; want a warning and no recommendation", got.Recommended, got.Warning)
	}
}

func TestCursorColumnsFromSampleWithoutConventionalName(t *testing.T) {
	cols := cursorColumnsFromSample(map[string]int{"syncedOn": 3}, 3)
	if len(cols) != 1 || cols[0].Recommended {
		t.Fatalf("columns = %+v; want one unrecommended column", cols)
	}
	if cols := cursorColumnsFromSample(nil, 0); len(cols) != 0 {
		t.Fatalf("empty sample = %+v", cols)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	in := time.Date(2026, 11, 30, 6, 30, 0, 123456000, time.FixedZone("IST", 5*3600+1800))
	got, err := parseCursor(formatCursor(in))
	if err != nil || !got.Equal(in) {
		t.Fatalf("round trip = %v, %v; want %v", got, err, in)
	}
	if _, err := parseCursor("yesterday"); err == nil {
		t.Fatal("want an error for a non-timestamp cursor")
	}
}

func TestBackfillPlanResumesByDocumentID(t *testing.T) {
	backfill := checkpoint.AsIncrementalBackfill(freshKeyset(), []string{"updatedAt", colDocumentID}, cursorTypes,
		[]string{"2026-11-30T00:00:00Z", "u9"}, 0)
	plan := checkpoint.MergeShardDelta(backfill.ToCheckpoint("users"), checkpoint.NewShardDelta("users", 0, []string{"u3"}))
	after, err := resumeAfter(plan)
	if err != nil || after != "u3" {
		t.Fatalf("resumeAfter = %q, %v; want u3", after, err)
	}

	promoted, ok := checkpoint.PromoteIncrementalBackfill(plan)
	if !ok {
		t.Fatal("backfill did not promote")
	}
	ks, _ := checkpoint.ParseKeyset(promoted)
	if ks.Mode != checkpoint.ModeIncremental || ks.Cols[0] != "updatedAt" || ks.Shards[0].Key[1] != "u9" {
		t.Fatalf("promoted plan = %+v; want the captured watermark", ks)
	}
}
