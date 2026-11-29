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
}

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
