package httpapi

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/connectors/http/manifest"
)

const responseTokenManifest = `
version: 1
name: export
display_name: Export
description: Generic export fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
config:
  tenant_id: {type: string}
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /export
    primary_key: [id]
    fields:
      id: int64
    response:
      records: $.data
      pagination:
        cursor:
          strict: true
          response: continueFrom
          request: query.from
          more: hasMore
    incremental:
      response_cursor: continueFrom
      start_param: from
      inject_into: query
`

func responseTokenTestSource(t *testing.T, handler http.HandlerFunc) *Source {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	src := NewManifest([]byte(strings.Replace(responseTokenManifest, "base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{"tenant_id": "42"})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

func TestResponseTokenExportContinuation(t *testing.T) {
	ctx := context.Background()
	calls := 0
	src := responseTokenTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		expected := []string{"", "z", "b", "a"}
		if calls >= len(expected) {
			t.Fatal("unexpected page")
		}
		if r.URL.Query().Get("from") != expected[calls] {
			t.Errorf("from=%q want %q", r.URL.Query().Get("from"), expected[calls])
		}
		calls++
		switch calls {
		case 1:
			fmt.Fprint(w, `{"data":[],"hasMore":true,"continueFrom":"z"}`)
		case 2:
			fmt.Fprint(w, `{"data":[{"id":1}],"hasMore":true,"continueFrom":"b"}`)
		case 3:
			fmt.Fprint(w, `{"data":[],"hasMore":false,"continueFrom":"a"}`)
		case 4:
			fmt.Fprint(w, `{"data":[],"hasMore":false,"continueFrom":"0"}`)
		}
	})
	plan, err := src.PlanIncremental(ctx, []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sink collectSink
	if err := src.ExtractFrom(ctx, &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan); err != nil {
		t.Fatal(err)
	}
	if got := sink.checkpoints["items"]; !reflect.DeepEqual(got, []string{"a"}) {
		t.Fatalf("checkpoint = %v", got)
	}
	if len(sink.records) != 1 || len(sink.records[0].Key) != 0 {
		t.Fatal("export token leaked into row state")
	}
	cp, _ := checkpoint.ParseKeyset(plan["items"])
	cp.Shards[0].Key = sink.checkpoints["items"]
	plan["items"] = cp.ToCheckpoint("items")
	plan, err = src.PlanIncremental(ctx, []string{"items"}, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	sink = collectSink{}
	if err := src.ExtractFrom(ctx, &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sink.checkpoints["items"], []string{"0"}) {
		t.Fatal("empty run did not advance")
	}
	if columns, err := src.CursorColumns(ctx, "items"); err != nil || len(columns) != 0 {
		t.Fatalf("opaque cursor exposed as column: %v %v", columns, err)
	}
	policy, err := filament.ResolveWriteVersionPolicy(ctx, src, "items", filament.ResourceCursorConfig{}, filament.ModeIncremental, filament.WriteUpsert)
	if err != nil || policy.Strategy != filament.VersionInsertOrder {
		t.Fatalf("version policy = %v %v", policy, err)
	}
	// A token from a different tenant must not be reused.
	src.connector.creds["tenant_id"] = "43"
	next, err := src.PlanIncremental(ctx, []string{"items"}, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	reset, _ := checkpoint.ParseKeyset(next["items"])
	if len(reset.Shards[0].Key) != 0 {
		t.Fatal("reused another tenant's token")
	}
}

func TestResponseTokenRejectsInvalidExportEnvelopes(t *testing.T) {
	for _, body := range []string{
		`{"data":[],"hasMore":false}`, `{"data":[],"hasMore":false,"continueFrom":null}`,
		`{"data":[],"continueFrom":"x"}`, `{"data":[],"hasMore":"false","continueFrom":"x"}`,
		`{"hasMore":false,"continueFrom":"x"}`, `{"data":{},"hasMore":false,"continueFrom":"x"}`,
		`{"data":[],"hasMore":true,"continueFrom":"same"}`,
	} {
		t.Run(body, func(t *testing.T) {
			calls := 0
			src := responseTokenTestSource(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls > 2 {
					t.Fatal("cursor cycle")
				}
				fmt.Fprint(w, body)
			})
			plan, err := src.PlanIncremental(context.Background(), []string{"items"}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			var sink collectSink
			if err := src.ExtractFrom(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan); err == nil {
				t.Fatal("accepted invalid envelope")
			}
			if len(sink.checkpoints) != 0 {
				t.Fatal("failed run emitted terminal token")
			}
		})
	}
}

func TestResponseTokenFailedTokenDoesNotRestartFullRead(t *testing.T) {
	calls := 0
	src := responseTokenTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Query().Get("from") != "saved" {
			t.Error("discarded saved token")
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"invalid continuation"}`)
	})
	plan, err := src.PlanIncremental(context.Background(), []string{"items"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cp, _ := checkpoint.ParseKeyset(plan["items"])
	cp.Shards[0].Key = []string{"saved"}
	plan["items"] = cp.ToCheckpoint("items")
	var sink collectSink
	if err := src.ExtractFrom(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, plan); err == nil {
		t.Fatal("request should fail")
	}
	if calls != 1 || len(sink.checkpoints) != 0 {
		t.Fatalf("calls=%d checkpoints=%v", calls, sink.checkpoints)
	}
}

func TestResponseTokenValidation(t *testing.T) {
	for _, replacement := range []string{
		"response_cursor: continueFrom\n      cursor_field: id",
		"response_cursor: continueFrom\n      comparator: lex",
		"response_cursor: continueFrom\n      overlap_seconds: 1",
		"response_cursor: other",
	} {
		if _, err := manifest.Parse([]byte(strings.Replace(responseTokenManifest, "response_cursor: continueFrom", replacement, 1))); err == nil {
			t.Fatalf("accepted %s", replacement)
		}
	}
	src := responseTokenTestSource(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
	for _, cfg := range []filament.ResourceCursorConfig{{Field: "id"}, {LookbackSeconds: 1}} {
		if _, err := src.PlanIncremental(t.Context(), []string{"items"}, nil, map[string]filament.ResourceCursorConfig{"items": cfg}); err == nil {
			t.Fatal("accepted row cursor configuration")
		}
	}
}

func TestResponseCursorUpgrade(t *testing.T) {
	m, err := manifest.Load("manifests/servicetitan/v2/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	src := &Source{connector: &Connector{manifest: m, creds: map[string]string{"tenant_id": "1"}, logger: slog.New(slog.NewTextHandler(&logs, nil))}}
	const current = "v1:fc26c5dad84556f052a15e927b709d05782add82170d366baeea9c03256e0352"
	// Captured from the tagged ServiceTitan jobs manifests with tenant_id=1.
	for release, hash := range map[string]string{
		"v0.60.0": "59b3714a493fa4866c7b71bca61cede04fa4b3afa06e42734a20517f89b28177",
		"v0.62.0": "e2f07836f0c7d8f71e3f590846c0fd7d470a602941e92b352d0d010209f2aa63",
		"v0.66.0": "ab4099a5ac6718371a54bc2b6c5d83e9b734685d29b91413bdb1b2c766fd753b",
		"current": current,
	} {
		t.Run(release, func(t *testing.T) {
			logs.Reset()
			src.connector.creds["tenant_id"] = "1"
			old := checkpoint.KeysetCheckpoint{
				Mode: checkpoint.ModeIncremental, Cols: []string{"jobs_export_token"}, Types: []string{"string"},
				Meta: map[string]string{"response_cursor": hash}, Shards: []checkpoint.KeysetShard{{Key: []string{"opaque-token"}}},
			}
			plan := func() checkpoint.KeysetCheckpoint {
				t.Helper()
				next, err := src.PlanIncremental(t.Context(), []string{"jobs"}, map[string]filament.Checkpoint{"jobs": old.ToCheckpoint("jobs")}, nil)
				if err != nil {
					t.Fatal(err)
				}
				cp, ok := checkpoint.ParseKeyset(next["jobs"])
				if !ok || len(cp.Shards) != 1 {
					t.Fatalf("invalid plan: %+v", cp)
				}
				return cp
			}
			cp := plan()
			if cp.Meta["response_cursor"] != current || !reflect.DeepEqual(cp.Shards[0].Key, []string{"opaque-token"}) || logs.Len() != 0 {
				t.Fatalf("expected silent migration, got %+v, logs %s", cp, logs.String())
			}
			src.connector.creds["tenant_id"] = "2"
			if len(plan().Shards[0].Key) != 0 {
				t.Fatal("reused a different tenant's token")
			}
			log := logs.String()
			if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "resource=jobs") || strings.Contains(log, "opaque-token") {
				t.Fatalf("unexpected discard warning: %s", log)
			}
		})
	}
}

func TestResponseCursorIdentityInputs(t *testing.T) {
	m, err := manifest.Load("manifests/servicetitan/v2/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	src := &Source{connector: &Connector{manifest: m, creds: map[string]string{"tenant_id": "1", "client_secret": "before"}}}
	jobs, ok := src.manifestResource("jobs")
	if !ok {
		t.Fatal("missing jobs")
	}
	original := src.responseCursorIdentity(jobs)
	src.connector.creds["client_secret"] = "after"
	jobs.Fields = nil
	jobs.After = nil
	jobs.Pagination.ZeroBasedPages = true
	if src.responseCursorIdentity(jobs) != original {
		t.Fatal("rotation or unrelated manifest changes reset the token")
	}
	for name, change := range map[string]func(*manifest.Resource){
		"path":    func(r *manifest.Resource) { r.Path += "/other" },
		"query":   func(r *manifest.Resource) { r.Query = map[string]string{"includeRecentChanges": "true"} },
		"cursor":  func(r *manifest.Resource) { r.Pagination.CursorParam = "other" },
		"more":    func(r *manifest.Resource) { r.Pagination.HasMorePath = "more" },
		"records": func(r *manifest.Resource) { r.Response.RecordsPath = "items" },
	} {
		r := jobs
		change(&r)
		if src.responseCursorIdentity(r) == original {
			t.Errorf("%s change preserved token", name)
		}
	}
	m.Connection.BaseURL = "https://other.example.com"
	if src.responseCursorIdentity(jobs) == original {
		t.Fatal("base URL change preserved token")
	}
}
