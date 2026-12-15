package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/connectors/http/pagination"
)

// A resumed parent walk must still fan out over every parent. Parent
// captures live in memory only, so resuming the parent at its last acked
// page would fetch children for that page's parents alone and silently
// drop the rest. The control is a fresh extract of the same resources.
func TestResumedParentWalkFetchesChildrenForEveryParent(t *testing.T) {
	ctx := context.Background()
	var firstPageRequests int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/parents" && r.URL.Query().Get("after") == "":
			firstPageRequests++
			fmt.Fprint(w, `{"items":[{"id":"parent-a"}],"next":"two","has_more":true}`)
		case r.URL.Path == "/parents":
			fmt.Fprint(w, `{"items":[{"id":"parent-b"}],"has_more":false}`)
		case strings.HasPrefix(r.URL.Path, "/parents/"):
			fmt.Fprint(w, `[{"id":"child-of-`+strings.Split(r.URL.Path, "/")[2]+`"}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()

	path := filepath.Join(t.TempDir(), "manifest.yaml")
	data := fmt.Sprintf(`version: 1
name: parent_resume
display_name: Parent resume
description: Parent resume test.
dark_logo_url: https://cdn.example.com/dark.svg
light_logo_url: https://cdn.example.com/light.svg
connection:
  base_url: %s
resources:
  - name: parents
    path: /parents
    primary_key: [id]
    fields:
      id: string
    capture: {parent_id: id}
    response:
      records: $.items
      pagination:
        cursor:
          response: next
          request: query.after
          more: has_more
  - name: children
    path: /parents/{parent_id}/children
    params: {parent_id: parent.parent_id}
    for_each: parents
    primary_key: [id]
    fields:
      id: string
    response:
      records: $
      pagination: none
discovery:
  mode: static
  include: [parents, children]
`, api.URL)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	newSrc := func() *Source {
		src := New()
		if err := src.Configure(ctx, filament.NewConfig(map[string]any{"manifest_path": path})); err != nil {
			t.Fatalf("configure: %v", err)
		}
		t.Cleanup(func() { _ = src.Teardown(ctx) })
		return src
	}
	childIDs := func(sink *collectSink) []string {
		var ids []string
		for _, rec := range sink.records {
			if rec.Resource == "children" {
				ids = append(ids, rec.ID)
			}
		}
		slices.Sort(ids)
		return ids
	}
	want := []string{"child-of-parent-a", "child-of-parent-b"}
	opts := filament.ExtractOpts{Resources: []string{"parents", "children"}, Parallelism: 1}

	var control collectSink
	if err := newSrc().Extract(ctx, &control, opts); err != nil {
		t.Fatalf("control extract: %v", err)
	}
	if got := childIDs(&control); !slices.Equal(got, want) {
		t.Fatalf("control children = %v, want %v", got, want)
	}

	// Checkpoint as persisted once page two's parent record was acked: its
	// key is page two's pagination state. The run then died during the
	// child phase and is retried from this checkpoint.
	prev := map[string]filament.Checkpoint{
		"parents": checkpoint.KeysetCheckpoint{
			Cols:   []string{"pagination_state"},
			Types:  []string{"string"},
			Shards: []checkpoint.KeysetShard{{Key: []string{pagination.State{Cursor: "two"}.Checkpoint()}}},
		}.ToCheckpoint("parents"),
	}
	var resumed collectSink
	if err := newSrc().ExtractFrom(ctx, &resumed, opts, prev); err != nil {
		t.Fatalf("resumed extract: %v", err)
	}
	if got := childIDs(&resumed); !slices.Equal(got, want) {
		t.Fatalf("resumed children = %v, want %v", got, want)
	}

	// Without a selected child, nothing needs the full parent set, so the
	// parent walk still resumes at its checkpoint instead of restarting.
	firstPageRequests = 0
	var parentOnly collectSink
	parentOpts := filament.ExtractOpts{Resources: []string{"parents"}, Parallelism: 1}
	if err := newSrc().ExtractFrom(ctx, &parentOnly, parentOpts, prev); err != nil {
		t.Fatalf("parent-only resumed extract: %v", err)
	}
	if firstPageRequests != 0 {
		t.Fatalf("parent-only resume refetched the first page %d times, want resume from checkpoint", firstPageRequests)
	}
}
