//go:build integration

package firestore_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"github.com/apache/arrow-go/v18/arrow/array"
	"google.golang.org/genproto/googleapis/type/latlng"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	_ "github.com/galaxy-io/filament/connectors/firestore" // registers "firestore"
	source "github.com/galaxy-io/filament/connectors/firestore/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

const (
	projectID = "filament-test"
	// userCount spans three source pages of 500.
	userCount = 1203
)

func TestFirestoreSource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	emu := testcontainers.FirestoreEmulatorContainer(t)
	t.Setenv("FIRESTORE_EMULATOR_HOST", emu.Host)

	seed, err := firestore.NewClient(ctx, projectID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = seed.Close() })

	joined := time.Date(2026, 11, 30, 6, 30, 0, 123456000, time.UTC)
	writer := seed.BulkWriter(ctx)
	for i := range userCount {
		if _, err := writer.Set(seed.Collection("users").Doc(userID(i)), map[string]any{"n": int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writer.Set(seed.Collection("types").Doc("all"), map[string]any{
		"name":     "Ada",
		"age":      int64(36),
		"score":    9.5,
		"active":   true,
		"missing":  nil,
		"joined":   joined,
		"avatar":   []byte{0xde, 0xad, 0xbe, 0xef},
		"location": &latlng.LatLng{Latitude: 51.5, Longitude: -0.12},
		"manager":  seed.Collection("users").Doc(userID(2)),
		"tags":     []any{"a", int64(1)},
		"address":  map[string]any{"city": "London"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Set(seed.Collection("types").Doc("empty"), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	// A subcollection is not a top-level resource.
	if _, err := writer.Set(seed.Collection("users").Doc(userID(0)).Collection("orders").Doc("o1"), map[string]any{"total": 5.0}); err != nil {
		t.Fatal(err)
	}
	writer.End()

	cfg := filament.NewConfig(map[string]any{"project_id": projectID})
	src := source.New()
	if err := src.TestConnection(ctx, cfg); err != nil {
		t.Fatalf("test connection: %v", err)
	}
	if err := src.Configure(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(ctx) })

	t.Run("discovers top-level collections", func(t *testing.T) {
		got, err := src.Discover(ctx, filament.DiscoverOpts{})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, r := range got.Resources {
			names = append(names, r.Name)
			if !slices.Equal(r.PrimaryKey, []string{"document_path"}) || r.Schema == nil {
				t.Errorf("%s: primary key %v schema %v", r.Name, r.PrimaryKey, r.Schema)
			}
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"types", "users"}) {
			t.Fatalf("collections = %v, want [types users]", names)
		}
	})

	t.Run("reads every page in document order", func(t *testing.T) {
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.Extract(ctx, out, filament.ExtractOpts{Resources: []string{"users"}}); err != nil {
			t.Fatal(err)
		}
		records := testutil.DataRecords(out.Records)
		if len(records) != userCount {
			t.Fatalf("rows = %d, want %d", len(records), userCount)
		}
		for i, r := range records {
			if want := "users/" + userID(i); r.ID != want {
				t.Fatalf("row %d = %q, want %q", i, r.ID, want)
			}
			if !slices.Equal(r.Key, []string{userID(i)}) {
				t.Fatalf("row %q carries resume key %v", r.ID, r.Key)
			}
		}
	})

	t.Run("converts every value type", func(t *testing.T) {
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.Extract(ctx, out, filament.ExtractOpts{Resources: []string{"types"}}); err != nil {
			t.Fatal(err)
		}
		rows := renderRows(t, out, "types")
		if len(rows) != 2 {
			t.Fatalf("rows = %d, want 2", len(rows))
		}
		all, empty := rows[0], rows[1]
		if all["document_id"] != "all" || all["document_path"] != "types/all" || all["create_time"] == "(null)" || all["update_time"] == "(null)" {
			t.Fatalf("identity columns = %v", all)
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(all["data"]), &data); err != nil {
			t.Fatalf("data is not JSON: %v (%s)", err, all["data"])
		}
		want := map[string]any{
			"name":     "Ada",
			"age":      float64(36),
			"score":    9.5,
			"active":   true,
			"missing":  nil,
			"joined":   "2026-11-30T06:30:00.123456Z",
			"avatar":   "3q2+7w==",
			"location": map[string]any{"latitude": 51.5, "longitude": -0.12},
			"manager":  "users/" + userID(2),
			"tags":     []any{"a", float64(1)},
			"address":  map[string]any{"city": "London"},
		}
		for k, v := range want {
			got, _ := json.Marshal(data[k])
			exp, _ := json.Marshal(v)
			if string(got) != string(exp) {
				t.Errorf("data.%s = %s, want %s", k, got, exp)
			}
		}
		if empty["document_id"] != "empty" || empty["data"] != "{}" {
			t.Errorf("empty document = %v, want data {}", empty)
		}
	})

	t.Run("resumes after the saved document", func(t *testing.T) {
		plans, err := src.PlanResume(ctx, []string{"users"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		const resumeAt = 600
		plans["users"] = checkpoint.MergeShardDelta(plans["users"], checkpoint.NewShardDelta("users", 0, []string{userID(resumeAt)}))
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.ExtractFrom(ctx, out, filament.ExtractOpts{Resources: []string{"users"}}, plans); err != nil {
			t.Fatal(err)
		}
		records := testutil.DataRecords(out.Records)
		if len(records) != userCount-resumeAt-1 {
			t.Fatalf("rows = %d, want %d", len(records), userCount-resumeAt-1)
		}
		if first := records[0].ID; first != "users/"+userID(resumeAt+1) {
			t.Fatalf("first row = %q, want the one after %s", first, userID(resumeAt))
		}
	})

	t.Run("honors the row limit across collections", func(t *testing.T) {
		out := &testutil.CollectSink{}
		defer out.Release()
		if err := src.Extract(ctx, out, filament.ExtractOpts{Resources: []string{"types", "users"}, Limit: 5}); err != nil {
			t.Fatal(err)
		}
		records := testutil.DataRecords(out.Records)
		if len(records) != 5 {
			t.Fatalf("rows = %d, want 5", len(records))
		}
		if records[0].Resource != "types" || records[2].Resource != "users" {
			t.Fatalf("resources = %s, %s; want types then users", records[0].Resource, records[2].Resource)
		}
	})

	t.Run("incremental", func(t *testing.T) { testIncremental(t, ctx, seed, src) })
}

// testIncremental walks one collection through a backfill, its promotion to a
// watermark, forward reads, a resume between tied timestamps, and a lookback.
func testIncremental(t *testing.T, ctx context.Context, seed *firestore.Client, src *source.Source) {
	const resource = "events"
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	events := seed.Collection(resource)
	set := func(id string, data map[string]any) {
		t.Helper()
		if _, err := events.Doc(id).Set(ctx, data); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 10 {
		set(eventID(i), map[string]any{"updatedAt": t0.Add(time.Duration(i) * time.Minute), "createdAt": t0, "n": int64(i)})
	}
	set(eventID(10), map[string]any{"n": int64(10)})                      // no cursor field
	set(eventID(11), map[string]any{"updatedAt": "2026", "n": int64(11)}) // cursor is not a timestamp

	read := func(t *testing.T, plans map[string]filament.Checkpoint) []testutil.Record {
		t.Helper()
		out := &testutil.CollectSink{}
		t.Cleanup(out.Release)
		if err := src.ExtractFrom(ctx, out, filament.ExtractOpts{Resources: []string{resource}}, plans); err != nil {
			t.Fatal(err)
		}
		return testutil.DataRecords(out.Records)
	}
	ids := func(records []testutil.Record) []string {
		out := make([]string, len(records))
		for i, r := range records {
			out[i] = r.ID
		}
		return out
	}
	want := func(t *testing.T, got []testutil.Record, nums ...int) {
		t.Helper()
		exp := make([]string, len(nums))
		for i, n := range nums {
			exp[i] = resource + "/" + eventID(n)
		}
		if !slices.Equal(ids(got), exp) {
			t.Fatalf("rows = %v, want %v", ids(got), exp)
		}
	}

	columns, err := src.CursorColumns(ctx, resource)
	if err != nil {
		t.Fatal(err)
	}
	// Two sampled documents have no timestamp updatedAt, so it is offered with
	// a warning but not recommended.
	var updatedAt *filament.CursorColumn
	for i, c := range columns {
		if c.Recommended {
			t.Errorf("%s is recommended", c.Name)
		}
		if c.Name == "updatedAt" {
			updatedAt = &columns[i]
		}
	}
	if updatedAt == nil || !updatedAt.Eligible || updatedAt.Warning == "" {
		t.Fatalf("updatedAt column = %+v; want eligible with a warning", updatedAt)
	}
	if _, err := src.PlanIncremental(ctx, []string{resource}, nil, nil); err == nil {
		t.Fatal("planning without a configured or recommended cursor succeeded")
	}
	cursor := map[string]filament.ResourceCursorConfig{resource: {Field: "updatedAt"}}

	// The first run backfills every document, including those the cursor
	// cannot select, and records the watermark captured before it started.
	plans, err := src.PlanIncremental(ctx, []string{resource}, nil, cursor)
	if err != nil {
		t.Fatal(err)
	}
	backfill := read(t, plans)
	want(t, backfill, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11)

	// What the tracker does once the backfill commits.
	done := checkpoint.MergeShardDelta(plans[resource], checkpoint.NewShardDelta(resource, 0, backfill[len(backfill)-1].Key))
	watermark, ok := checkpoint.PromoteIncrementalBackfill(done)
	if !ok {
		t.Fatal("backfill did not promote to a watermark")
	}
	if ks, _ := checkpoint.ParseKeyset(watermark); !slices.Equal(ks.Shards[0].Key, []string{"2026-01-01T00:09:00Z", eventID(9)}) {
		t.Fatalf("watermark = %v, want the newest event before the backfill", ks.Shards[0].Key)
	}
	prev := map[string]filament.Checkpoint{resource: watermark}

	// Two documents move to the same new timestamp, one is created, and one
	// without a cursor is created.
	set(eventID(5), map[string]any{"updatedAt": t1, "n": int64(5)})
	set(eventID(2), map[string]any{"updatedAt": t1, "n": int64(2)})
	set(eventID(20), map[string]any{"updatedAt": t1.Add(time.Minute), "n": int64(20)})
	set(eventID(21), map[string]any{"n": int64(21)})

	t.Run("reads changes after the watermark", func(t *testing.T) {
		plans, err := src.PlanIncremental(ctx, []string{resource}, prev, map[string]filament.ResourceCursorConfig{resource: {Field: "updatedAt"}})
		if err != nil {
			t.Fatal(err)
		}
		got := read(t, plans)
		want(t, got, 2, 5, 20)
		if !slices.Equal(got[0].Key, []string{"2026-01-01T01:00:00Z", eventID(2)}) {
			t.Fatalf("resume key = %v", got[0].Key)
		}
	})

	t.Run("resumes between tied timestamps", func(t *testing.T) {
		plans, err := src.PlanIncremental(ctx, []string{resource}, prev, cursor)
		if err != nil {
			t.Fatal(err)
		}
		plans[resource] = checkpoint.MergeShardDelta(plans[resource], checkpoint.NewShardDelta(resource, 0, []string{"2026-01-01T01:00:00Z", eventID(2)}))
		want(t, read(t, plans), 5, 20)
	})

	t.Run("lookback re-reads the recent window", func(t *testing.T) {
		plans, err := src.PlanIncremental(ctx, []string{resource}, prev, map[string]filament.ResourceCursorConfig{resource: {Field: "updatedAt", LookbackSeconds: 300}})
		if err != nil {
			t.Fatal(err)
		}
		// From 00:04 inclusive. Events 2 and 5 moved to 01:00.
		want(t, read(t, plans), 4, 6, 7, 8, 9, 2, 5, 20)
	})

	t.Run("a field no document holds backfills everything", func(t *testing.T) {
		plans, err := src.PlanIncremental(ctx, []string{resource}, nil, map[string]filament.ResourceCursorConfig{resource: {Field: "deletedAt"}})
		if err != nil {
			t.Fatal(err)
		}
		// No document holds the field, so the backfill still reads the
		// collection and the promoted watermark starts from the beginning.
		if n := len(read(t, plans)); n != 14 {
			t.Fatalf("backfill rows = %d, want 14", n)
		}
	})
}

func eventID(i int) string { return fmt.Sprintf("e%03d", i) }

func userID(i int) string { return fmt.Sprintf("u%04d", i) }

// renderRows returns each row of a resource as column name to ValueStr.
func renderRows(t *testing.T, out *testutil.CollectSink, resource string) []map[string]string {
	t.Helper()
	var rows []map[string]string
	for _, batch := range out.BatchesFor(resource) {
		rec := batch.Rows()
		for i := range int(rec.NumRows()) {
			row := map[string]string{}
			for c, f := range rec.Schema().Fields() {
				col := rec.Column(c)
				if col.IsNull(i) {
					row[f.Name] = "(null)"
					continue
				}
				if s, ok := col.(*array.String); ok {
					row[f.Name] = s.Value(i)
					continue
				}
				row[f.Name] = col.ValueStr(i)
			}
			rows = append(rows, row)
		}
	}
	return rows
}
