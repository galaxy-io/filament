package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/http/pagination"
)

const throttleTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  rate_limit:
    dynamic:
      remaining_header: Budget-Remaining
      reset_header: Budget-Reset
      reset_format: unix_seconds
    responses:
      - status: 403
        header: Retry-After
      - status: 403
        header: Budget-Remaining
        header_value: "0"
      - status: 403
        body_path: error.detail
        body_contains: capacity exhausted
        backoff_seconds: 90
resources:
  - name: items
    path: /items
    records: $
    primary_key: [id]
    fields:
      id: int64
    response:
      poll_pending: true
`

func throttleTestSource(t *testing.T, handler http.HandlerFunc) *Source {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	src := NewManifest([]byte(strings.Replace(throttleTestManifest, "base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(nil)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

func throttleTestSpec(t *testing.T) manifest.RateLimit {
	t.Helper()
	m, err := manifest.Parse([]byte(throttleTestManifest))
	if err != nil {
		t.Fatal(err)
	}
	return m.Connection.RateLimit
}

func TestHTTPForbiddenRateLimitRetries(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls atomic.Int64
			src := throttleTestSource(t, func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(status)
					fmt.Fprint(w, `{"message":"rate limited"}`)
					return
				}
				fmt.Fprint(w, `[{"id":1}]`)
			})
			var sink collectSink
			var retries atomic.Int64
			if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{
				Resources: []string{"items"},
				Observe: func(p filament.SourceProgress) {
					if p.Kind == filament.SourceProgressRateLimited {
						retries.Add(1)
					}
				},
			}); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 2 || retries.Load() != 1 || len(sink.records) != 1 {
				t.Fatalf("calls=%d retries=%d rows=%d", calls.Load(), retries.Load(), len(sink.records))
			}
		})
	}
}

func TestHTTPForbiddenPermissionsAreFatal(t *testing.T) {
	var calls atomic.Int64
	src := throttleTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"detail":"permission denied"}}`)
	})
	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if err == nil || !strings.Contains(err.Error(), "403") || calls.Load() != 1 {
		t.Fatalf("calls=%d error=%v", calls.Load(), err)
	}
}

func TestRateLimitDelay(t *testing.T) {
	spec := throttleTestSpec(t)
	limited := []byte(`{"error":{"detail":"Capacity exhausted. Try again later."}}`)
	for _, tc := range []struct {
		name             string
		status           int
		headers          map[string]string
		body             []byte
		attempt          int
		minimum, maximum time.Duration
	}{
		{"server delay exceeds fallback cap", 429, map[string]string{"Retry-After": "120"}, nil, 0, 120 * time.Second, 120 * time.Second},
		{"configured backoff", 403, nil, limited, 0, 90 * time.Second, 90 * time.Second},
		{"configured backoff increases", 403, nil, limited, 2, 6 * time.Minute, 6 * time.Minute},
		{"explicit delay takes precedence", 403, map[string]string{"Retry-After": "2"}, limited, 0, 2 * time.Second, 2 * time.Second},
		{"http date", 429, map[string]string{"Retry-After": time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)}, nil, 0, 119 * time.Second, 120 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: make(http.Header)}
			for k, v := range tc.headers {
				resp.Header.Set(k, v)
			}
			got, limited := rateLimitDelay(resp, tc.body, tc.attempt, spec)
			if !limited {
				t.Fatal("throttling was not recognized")
			}
			if got < tc.minimum || got > tc.maximum {
				t.Fatalf("delay=%s, want [%s,%s]", got, tc.minimum, tc.maximum)
			}
		})
	}
}

func TestHTTPRateLimitWaitCanBeCancelled(t *testing.T) {
	src := throttleTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var sink collectSink
	err := src.Extract(ctx, &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error=%v, want cancellation", err)
	}
}

func TestHTTPNoContentIsEmptyButInvalidJSONFails(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusOK} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			src := throttleTestSource(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) })
			var sink collectSink
			err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
			if (err == nil) != (status == http.StatusNoContent) {
				t.Fatalf("status=%d error=%v", status, err)
			}
			if len(sink.records) != 0 {
				t.Fatal("empty response emitted rows")
			}
		})
	}
}

func gongTestSource(t *testing.T, handler http.HandlerFunc) *Source {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	src := catalogSource(t, "gong@v2")
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{
		"access_key":        "key",
		"access_key_secret": "secret",
		"base_url":          api.URL,
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

func TestHTTPEmptyResponseRule(t *testing.T) {
	// Gong answers 404 with this body when a filter matches no calls.
	const emptyBody = `{"requestId":"sanitized","errors":["No calls found corresponding to the provided filters"]}`
	for _, tc := range []struct {
		name, body, resource string
		wantEmpty            bool
	}{
		{"matched rule", emptyBody, "calls", true},
		{"unrelated 404", `{"errors":["Resource not found"]}`, "calls", false},
		{"resource without rule", emptyBody, "users", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := gongTestSource(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, tc.body)
			})
			var sink collectSink
			err := src.Extract(t.Context(), &sink, filament.ExtractOpts{Resources: []string{tc.resource}})
			if (err == nil) != tc.wantEmpty || len(sink.records) != 0 {
				t.Fatalf("rows=%d error=%v", len(sink.records), err)
			}
		})
	}
}

func TestHTTPStatusOnlyEmptyChild(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			src := isolationSource(t, &isolationAPI{childStatus: status})
			for i := range src.connector.manifest.Resources {
				res := &src.connector.manifest.Resources[i]
				if res.Name == "children" {
					res.Response.Empty = &manifest.EmptyResponseSpec{Status: http.StatusNotFound, StatusOnly: true}
				}
			}
			var sink collectSink
			err := src.Extract(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"children"}})
			if status == http.StatusForbidden {
				if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
					t.Fatalf("expected HTTP 403, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(sink.records) != 2 || sink.records[0].ID != "c-p1" || sink.records[1].ID != "c-p3" {
				t.Fatalf("expected children before and after the empty parent, got %v", sink.records)
			}
		})
	}
}

func TestHTTPPendingResponseCanBeCancelled(t *testing.T) {
	src := throttleTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{}`)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var sink collectSink
	err := src.Extract(ctx, &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error=%v, want cancellation", err)
	}
	if len(sink.records) != 0 {
		t.Fatal("pending responses must not be emitted")
	}
}

func TestRateLimitMatchingIsManifestScoped(t *testing.T) {
	spec := throttleTestSpec(t)
	for _, tc := range []struct {
		name, body string
		status     int
		headers    map[string]string
		want       bool
	}{
		{"body match", `{"error":{"detail":"CAPACITY EXHAUSTED"}}`, 403, nil, true},
		{"permission denial", `{"error":{"detail":"permission denied"}}`, 403, nil, false},
		{"wrong status", `{"error":{"detail":"capacity exhausted"}}`, 401, nil, false},
		{"wrong body path", `{"message":"capacity exhausted"}`, 403, nil, false},
		{"invalid JSON", `{"error":{"detail":"capacity exhausted"}} trailing`, 403, nil, false},
		{"wrong body type", `{"error":{"detail":{"value":"capacity exhausted"}}}`, 403, nil, false},
		{"header presence", "", 403, map[string]string{"Retry-After": "2"}, true},
		{"exhausted budget", "", 403, map[string]string{"Budget-Remaining": "0"}, true},
		{"available budget", "", 403, map[string]string{"Budget-Remaining": "1"}, false},
		{"unconfigured header", "", 403, map[string]string{"Other-Remaining": "0"}, false},
		{"standard status", "", 429, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tc.status, Header: make(http.Header)}
			for k, v := range tc.headers {
				resp.Header.Set(k, v)
			}
			if _, got := rateLimitDelay(resp, []byte(tc.body), 0, spec); got != tc.want {
				t.Fatalf("configured=%v, want %v", got, tc.want)
			}
			if _, got := rateLimitDelay(resp, []byte(tc.body), 0, manifest.RateLimit{}); got != (tc.status == 429) {
				t.Fatal("unconfigured provider-specific response was retried")
			}
		})
	}
	// Conditions on the same rule are conjunctive.
	rule := manifest.RateLimitResponse{Status: 403, Header: "Budget-Remaining", HeaderValue: "0", BodyPath: "error.detail", BodyContains: "capacity exhausted"}
	resp := &http.Response{StatusCode: 403, Header: http.Header{"Budget-Remaining": []string{"1"}}}
	if matchesRateLimit(resp, []byte(`{"error":{"detail":"capacity exhausted"}}`), rule) {
		t.Fatal("body match bypassed header condition")
	}
}

func TestHTTPBudgetResetUsesConfiguredLimiter(t *testing.T) {
	var calls atomic.Int64
	src := throttleTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Budget-Remaining", "0")
		w.Header().Set("Budget-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.WriteHeader(http.StatusForbidden)
	})
	// The retry backoff expires after one second; the limiter must hold the
	// next request until the budget resets or the caller cancels.
	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	var sink collectSink
	err := src.Extract(ctx, &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 1 {
		t.Fatalf("calls=%d error=%v", calls.Load(), err)
	}
}

const linkHeaderTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /items
    records: $
    primary_key: [id]
    fields:
      id: int64
    pagination:
      link: next
`

// TestHTTPLinkHeaderWalksRepeatedLinkFields pages an API that puts each Link
// relation in its own Link field — the second one holding rel="next" — rather
// than in a single comma-separated field. Both forms are the same list, so the
// walk must reach page 2 and emit both rows.
func TestHTTPLinkHeaderWalksRepeatedLinkFields(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `[{"id":2}]`)
			return
		}
		base := "http://" + r.Host + "/items"
		w.Header().Add("Link", `<`+base+`?page=9>; rel="last"`)
		w.Header().Add("Link", `<`+base+`?page=2>; rel="next"`)
		fmt.Fprint(w, `[{"id":1}]`)
	}))
	t.Cleanup(api.Close)

	src := NewManifest([]byte(strings.Replace(linkHeaderTestManifest,
		"base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(nil)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })

	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{
		Resources: []string{"items"},
	}); err != nil {
		t.Fatal(err)
	}

	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if strings.Join(ids, ",") != "1,2" {
		t.Fatalf("ids=%v, want [1 2] — the rel=\"next\" field after the first was not followed", ids)
	}
}

const cursorCycleTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /items
    records: $.data
    primary_key: [id]
    fields:
      id: int64
    pagination:
      cursor:
        response: next_cursor
        request: query.cursor
`

const nextURLCycleTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /items
    records: $.data
    primary_key: [id]
    fields:
      id: int64
    pagination:
      next_url: next
`

func paginationTestSource(t *testing.T, manifestYAML string, handler http.HandlerFunc) *Source {
	t.Helper()
	api := httptest.NewServer(handler)
	t.Cleanup(api.Close)
	src := NewManifest([]byte(strings.Replace(manifestYAML, "base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(nil)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

// TestHTTPPaginationCycleErrors pages APIs that hand back the same
// continuation token on every page. Without a guard the walk refetches the
// same page until the run context is cancelled; it must fail on the first
// repeat instead, the way strict mode already does.
func TestHTTPPaginationCycleErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest string
		handler  func(calls *atomic.Int64) http.HandlerFunc
	}{
		{
			name:     "cursor repeats",
			manifest: cursorCycleTestManifest,
			handler: func(calls *atomic.Int64) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"data":[{"id":%d}],"next_cursor":"abc123"}`, calls.Add(1))
				}
			},
		},
		{
			name:     "next_url repeats",
			manifest: nextURLCycleTestManifest,
			handler: func(calls *atomic.Int64) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"data":[{"id":%d}],"next":"/items?page=2"}`, calls.Add(1))
				}
			},
		},
		{
			name:     "link_header repeats",
			manifest: linkHeaderTestManifest,
			handler: func(calls *atomic.Int64) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Link", `<http://`+r.Host+`/items?page=2>; rel="next"`)
					fmt.Fprintf(w, `[{"id":%d}]`, calls.Add(1))
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			src := paginationTestSource(t, tc.manifest, tc.handler(&calls))
			var sink collectSink
			err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
			if err == nil || !strings.Contains(err.Error(), "pagination cycle") {
				t.Fatalf("calls=%d error=%v, want pagination cycle", calls.Load(), err)
			}
			if !isResourceScoped(err) {
				t.Fatalf("error=%v, want resource-scoped so isolation fails only this resource", err)
			}
			if calls.Load() != 2 {
				t.Fatalf("calls=%d, want 2 (cycle must be caught on the first repeat)", calls.Load())
			}
		})
	}
}

// TestHTTPPaginationCycleBackToEarlierToken pages an API whose cursor
// advances and then cycles back to an earlier token (A, B, A). The guard
// keeps every token it has seen, so the cycle must error on the page that
// hands back A again, not only when the same token repeats back to back.
func TestHTTPPaginationCycleBackToEarlierToken(t *testing.T) {
	var calls atomic.Int64
	handler := func(w http.ResponseWriter, r *http.Request) {
		tokens := []string{"token-a", "token-b", "token-a"}
		n := calls.Add(1)
		fmt.Fprintf(w, `{"data":[{"id":%d}],"next_cursor":%q}`, n, tokens[n-1])
	}
	src := paginationTestSource(t, cursorCycleTestManifest, handler)
	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if err == nil || !strings.Contains(err.Error(), "pagination cycle") {
		t.Fatalf("calls=%d error=%v, want pagination cycle", calls.Load(), err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3 (cycle must be caught when the earlier token returns)", calls.Load())
	}
}

// TestHTTPCursorWalkAdvances is the control for the cycle guard: distinct
// cursors page normally and a missing cursor terminates the walk.
func TestHTTPCursorWalkAdvances(t *testing.T) {
	var calls atomic.Int64
	src := paginationTestSource(t, cursorCycleTestManifest, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Query().Get("cursor") {
		case "c1":
			fmt.Fprint(w, `{"data":[{"id":2}],"next_cursor":"c2"}`)
		case "c2":
			fmt.Fprint(w, `{"data":[{"id":3}]}`)
		default:
			fmt.Fprint(w, `{"data":[{"id":1}],"next_cursor":"c1"}`)
		}
	})
	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if calls.Load() != 3 || strings.Join(ids, ",") != "1,2,3" {
		t.Fatalf("calls=%d ids=%v, want 3 calls and [1 2 3]", calls.Load(), ids)
	}
}

// TestHTTPStaleCursorFallbackResetsCycleGuard resumes from a checkpoint
// whose cursor the API has forgotten. The stale-cursor fallback restarts
// the walk from scratch, and the restarted walk legitimately revisits the
// stale token on its way through; the cycle guard must not treat that as
// a repeat, or the final page is never fetched.
func TestHTTPStaleCursorFallbackResetsCycleGuard(t *testing.T) {
	var stale atomic.Bool
	stale.Store(true)
	src := paginationTestSource(t, cursorCycleTestManifest, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "c1":
			fmt.Fprint(w, `{"data":[{"id":2}],"next_cursor":"c2"}`)
		case "c2":
			if stale.Swap(false) {
				// The resumed request: the API no longer knows c2.
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"unknown cursor"}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"id":3}]}`)
		default:
			fmt.Fprint(w, `{"data":[{"id":1}],"next_cursor":"c1"}`)
		}
	})
	prev := map[string]filament.Checkpoint{"items": checkpoint.KeysetCheckpoint{
		Cols:   []string{"pagination_state"},
		Shards: []checkpoint.KeysetShard{{Key: []string{pagination.State{Cursor: "c2"}.Checkpoint()}}},
	}.ToCheckpoint("items")}
	var sink collectSink
	if err := src.ExtractFrom(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}, prev); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if strings.Join(ids, ",") != "1,2,3" {
		t.Fatalf("ids=%v, want [1 2 3] (fallback restart must complete the full walk)", ids)
	}
}

const lastRecordTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
config:
  api_key:
    type: string
    required: true
  api_token:
    type: secret
    required: true
connection:
  base_url: https://example.com
  auth:
    header:
      name: Authorization
      value: OAuth oauth_consumer_key="{{ config.api_key }}", oauth_token="{{ config.api_token }}"
  headers: {Accept: application/json}
resources:
  - name: items
    path: /items
    query:
      limit: "2"
    pagination:
      last_record:
        field: id
        request: query.before
        page_size: 2
    primary_key: [id]
    fields:
      id: string
    response:
      records: $
`

// TestLastRecordPaginationWalksBeforeCursor pages a root-array API that caps
// at two rows per request and offers no next-page token. The first full page
// must continue with before set to the last record's id, and the short second
// page must end the walk. Every request must carry the templated OAuth
// Authorization header, never the credentials in the URL.
func TestLastRecordPaginationWalksBeforeCursor(t *testing.T) {
	var calls atomic.Int64
	var befores []string
	var authorizations []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		befores = append(befores, r.URL.Query().Get("before"))
		authorizations = append(authorizations, r.Header.Get("Authorization"))
		if got := r.URL.Query().Get("key"); got != "" {
			t.Errorf("request carried key in the URL query: %q", got)
		}
		if got := r.URL.Query().Get("token"); got != "" {
			t.Errorf("request carried token in the URL query: %q", got)
		}
		switch r.URL.Query().Get("before") {
		case "":
			fmt.Fprint(w, `[{"id":"a1"},{"id":"a2"}]`)
		case "a2":
			fmt.Fprint(w, `[{"id":"a3"}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(api.Close)

	src := NewManifest([]byte(strings.Replace(lastRecordTestManifest,
		"base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{
		"api_key": "test-key", "api_token": "test-token",
	})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })

	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{
		Resources: []string{"items"},
	}); err != nil {
		t.Fatal(err)
	}

	if calls.Load() != 2 {
		t.Fatalf("requests=%d, want 2 (one full page plus one short page)", calls.Load())
	}
	if len(befores) != 2 || befores[0] != "" || befores[1] != "a2" {
		t.Fatalf("before params=%v, want [\"\" \"a2\"]", befores)
	}
	const wantAuth = `OAuth oauth_consumer_key="test-key", oauth_token="test-token"`
	for i, got := range authorizations {
		if got != wantAuth {
			t.Fatalf("request %d Authorization=%q, want %q", i, got, wantAuth)
		}
	}
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if strings.Join(ids, ",") != "a1,a2,a3" {
		t.Fatalf("ids=%v, want [a1 a2 a3]", ids)
	}
}

const repeatedPageManifestTemplate = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /items
    pagination:
%s
    primary_key: [id]
    fields:
      id: int64
    response:
      records: $.data
`

func repeatedPageSource(t *testing.T, pagination string, handler http.HandlerFunc) (*Source, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(api.Close)

	manifestText := fmt.Sprintf(repeatedPageManifestTemplate, pagination)
	src := NewManifest([]byte(strings.Replace(manifestText,
		"base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(nil)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src, &calls
}

// TestHTTPOffsetPaginationErrorsOnRepeatedPage serves an API that ignores the
// offset parameter and always returns the same full page with has_more true.
// The walk must fail instead of refetching that page forever.
func TestHTTPOffsetPaginationErrorsOnRepeatedPage(t *testing.T) {
	src, calls := repeatedPageSource(t, `
      offset:
        offset: query.offset
        limit: query.limit
        page_size: 2
        more: has_more`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":1},{"id":2}],"has_more":true}`)
	})

	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if err == nil || !strings.Contains(err.Error(), "same 2 records") {
		t.Fatalf("err=%v, want a repeated-page error", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("requests=%d, want 2 (the repeat is caught on the second page)", calls.Load())
	}
	if len(sink.records) != 4 {
		t.Fatalf("records=%d, want 4 (two pages emitted before the error)", len(sink.records))
	}
}

// TestHTTPOffsetPaginationWalksHonoredOffsets is the control: an API that
// honors offset walks to a short final page and finishes.
func TestHTTPOffsetPaginationWalksHonoredOffsets(t *testing.T) {
	src, calls := repeatedPageSource(t, `
      offset:
        offset: query.offset
        limit: query.limit
        page_size: 2
        more: has_more`, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "", "0":
			fmt.Fprint(w, `{"data":[{"id":1},{"id":2}],"has_more":true}`)
		case "2":
			fmt.Fprint(w, `{"data":[{"id":3},{"id":4}],"has_more":true}`)
		default:
			fmt.Fprint(w, `{"data":[{"id":5}],"has_more":false}`)
		}
	})

	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("requests=%d, want 3", calls.Load())
	}
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if strings.Join(ids, ",") != "1,2,3,4,5" {
		t.Fatalf("ids=%v, want [1 2 3 4 5]", ids)
	}
}

// TestHTTPOffsetPaginationAllowsOverlappingPages keeps a walk whose pages
// overlap by one record, as offset walks over shifting data do. Only a page
// identical to its predecessor is an error.
func TestHTTPOffsetPaginationAllowsOverlappingPages(t *testing.T) {
	src, _ := repeatedPageSource(t, `
      offset:
        offset: query.offset
        limit: query.limit
        page_size: 2
        more: has_more`, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "", "0":
			fmt.Fprint(w, `{"data":[{"id":1},{"id":2}],"has_more":true}`)
		case "2":
			fmt.Fprint(w, `{"data":[{"id":2},{"id":3}],"has_more":true}`)
		default:
			fmt.Fprint(w, `{"data":[{"id":4}],"has_more":false}`)
		}
	})

	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if strings.Join(ids, ",") != "1,2,2,3,4" {
		t.Fatalf("ids=%v, want [1 2 2 3 4]", ids)
	}
}

// TestHTTPPagePaginationErrorsOnRepeatedPage serves an API that ignores the
// page parameter. The page number advances, so only the repeated records
// reveal that the walk is stuck.
func TestHTTPPagePaginationErrorsOnRepeatedPage(t *testing.T) {
	src, calls := repeatedPageSource(t, `
      page:
        number: query.page
        size: query.limit
        page_size: 2
        more: has_more`, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":1},{"id":2}],"has_more":true}`)
	})

	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if err == nil || !strings.Contains(err.Error(), "same 2 records") {
		t.Fatalf("err=%v, want a repeated-page error", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("requests=%d, want 2", calls.Load())
	}
}

// TestHTTPCursorPaginationErrorsWhenRecordsRepeatWithFreshCursor serves an
// API that mints a new cursor per page but never moves its records. A token
// repeat check cannot catch this; the repeated records can.
func TestHTTPCursorPaginationErrorsWhenRecordsRepeatWithFreshCursor(t *testing.T) {
	var page atomic.Int64
	src, calls := repeatedPageSource(t, `
      cursor:
        response: next_cursor
        request: query.cursor
        more: has_more`, func(w http.ResponseWriter, r *http.Request) {
		n := page.Add(1)
		fmt.Fprintf(w, `{"data":[{"id":1},{"id":2}],"next_cursor":"c%d","has_more":true}`, n)
	})

	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}})
	if err == nil || !strings.Contains(err.Error(), "same 2 records") {
		t.Fatalf("err=%v, want a repeated-page error", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("requests=%d, want 2", calls.Load())
	}
}

// TestHTTPOffsetPaginationEndsOnRepeatedFinalPage keeps a walk whose last
// page repeats its predecessor but ends the walk with has_more false. The
// repeat is only an error when the walk would continue past it.
func TestHTTPOffsetPaginationEndsOnRepeatedFinalPage(t *testing.T) {
	src, calls := repeatedPageSource(t, `
      offset:
        offset: query.offset
        limit: query.limit
        page_size: 2
        more: has_more`, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("offset") == "2" {
			fmt.Fprint(w, `{"data":[{"id":1},{"id":2}],"has_more":false}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":1},{"id":2}],"has_more":true}`)
	})

	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("requests=%d, want 2", calls.Load())
	}
	if len(sink.records) != 4 {
		t.Fatalf("records=%d, want 4", len(sink.records))
	}
}

const lastRecordBodyTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  headers: {Accept: application/json}
resources:
  - name: items
    path: /items/search
    method: POST
    body:
      encoding: json
      template:
        filter: {status: open}
        page: {size: 2}
    pagination:
      last_record:
        field: id
        request: body.page.after
        page_size: 2
    primary_key: [id]
    fields:
      id: string
    response:
      records: $.results
`

// TestLastRecordPaginationInjectsDottedBodyPath checks that a last_record
// cursor written to a dotted body path lands nested in the request body, next
// to the template's own fields, the same way the cursor paginator's body
// injection does. The first request carries no cursor at all.
func TestLastRecordPaginationInjectsDottedBodyPath(t *testing.T) {
	var bodies []map[string]any
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		bodies = append(bodies, body)
		page, _ := body["page"].(map[string]any)
		switch page["after"] {
		case nil:
			fmt.Fprint(w, `{"results":[{"id":"a1"},{"id":"a2"}]}`)
		case "a2":
			fmt.Fprint(w, `{"results":[{"id":"a3"}]}`)
		default:
			fmt.Fprint(w, `{"results":[]}`)
		}
	}))
	t.Cleanup(api.Close)

	src := NewManifest([]byte(strings.Replace(lastRecordBodyTestManifest,
		"base_url: https://example.com", "base_url: "+api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(nil)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })

	var sink collectSink
	if err := src.Extract(context.Background(), &sink, filament.ExtractOpts{
		Resources: []string{"items"},
	}); err != nil {
		t.Fatal(err)
	}

	if len(bodies) != 2 {
		t.Fatalf("requests=%d, want 2 (one full page plus one short page)", len(bodies))
	}
	first, _ := json.Marshal(bodies[0])
	if string(first) != `{"filter":{"status":"open"},"page":{"size":2}}` {
		t.Fatalf("first body=%s, want the template without a cursor", first)
	}
	second, _ := json.Marshal(bodies[1])
	if string(second) != `{"filter":{"status":"open"},"page":{"after":"a2","size":2}}` {
		t.Fatalf("second body=%s, want page.after nested next to page.size", second)
	}
	if _, flat := bodies[1]["page.after"]; flat {
		t.Fatalf("second body kept a flat %q key: %v", "page.after", bodies[1])
	}
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	if strings.Join(ids, ",") != "a1,a2,a3" {
		t.Fatalf("ids=%v, want [a1 a2 a3]", ids)
	}
}

const scrollTestManifest = `
version: 1
name: test
display_name: Test
description: Generic HTTP runtime fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection:
  base_url: https://example.com
  headers: {Accept: application/json}
resources:
  - name: companies
    path: /companies/scroll
    pagination:
      cursor:
        response: scroll_param
        request: query.scroll_param
        stop_on_empty: true
    primary_key: [id]
    fields:
      id: string
    response:
      records: data
`

// scrollAPI mimics a scroll endpoint that keeps returning a cursor on its
// final, empty page and answers 404 when that cursor is followed.
func scrollAPI(t *testing.T, pages map[string]string) (*httptest.Server, *[]string) {
	t.Helper()
	var params []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		param := r.URL.Query().Get("scroll_param")
		params = append(params, param)
		body, ok := pages[param]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"errors":[{"code":"not_found","message":"scroll parameter not found"}]}`)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(api.Close)
	return api, &params
}

func extractScroll(t *testing.T, manifest, baseURL string) ([]string, error) {
	t.Helper()
	src := NewManifest([]byte(strings.Replace(manifest,
		"base_url: https://example.com", "base_url: "+baseURL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{
		Resources: []string{"companies"},
	})
	var ids []string
	for _, rec := range sink.records {
		ids = append(ids, rec.ID)
	}
	return ids, err
}

// The final page has no records but still carries a cursor. With
// stop_on_empty the walk ends there instead of following the cursor into a 404.
func TestCursorStopOnEmptyEndsWalkOnEmptyPage(t *testing.T) {
	api, params := scrollAPI(t, map[string]string{
		"":   `{"data":[{"id":"c1"},{"id":"c2"}],"scroll_param":"s1"}`,
		"s1": `{"data":[{"id":"c3"}],"scroll_param":"s2"}`,
		"s2": `{"data":[],"scroll_param":"s3"}`,
	})
	ids, err := extractScroll(t, scrollTestManifest, api.URL)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if got := strings.Join(*params, ","); got != ",s1,s2" {
		t.Fatalf("scroll params=%q, want \",s1,s2\" (no request after the empty page)", got)
	}
	if strings.Join(ids, ",") != "c1,c2,c3" {
		t.Fatalf("ids=%v, want [c1 c2 c3]", ids)
	}
}

// A normal walk is unchanged by stop_on_empty: every page has records, and the
// walk ends when the cursor is dropped.
func TestCursorStopOnEmptyKeepsNormalMultiPageWalk(t *testing.T) {
	api, params := scrollAPI(t, map[string]string{
		"":   `{"data":[{"id":"c1"}],"scroll_param":"s1"}`,
		"s1": `{"data":[{"id":"c2"}],"scroll_param":"s2"}`,
		"s2": `{"data":[{"id":"c3"}]}`,
	})
	ids, err := extractScroll(t, scrollTestManifest, api.URL)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if got := strings.Join(*params, ","); got != ",s1,s2" {
		t.Fatalf("scroll params=%q, want \",s1,s2\"", got)
	}
	if strings.Join(ids, ",") != "c1,c2,c3" {
		t.Fatalf("ids=%v, want [c1 c2 c3]", ids)
	}
}

// Without stop_on_empty, cursor pagination keeps its existing behaviour: an
// empty page with a cursor is followed, so this API's 404 surfaces as an error.
func TestCursorWithoutStopOnEmptyFollowsCursorPastEmptyPage(t *testing.T) {
	api, params := scrollAPI(t, map[string]string{
		"":   `{"data":[{"id":"c1"}],"scroll_param":"s1"}`,
		"s1": `{"data":[],"scroll_param":"s2"}`,
	})
	manifest := strings.Replace(scrollTestManifest, "        stop_on_empty: true\n", "", 1)
	if manifest == scrollTestManifest {
		t.Fatal("fixture did not drop stop_on_empty")
	}
	_, err := extractScroll(t, manifest, api.URL)
	if err == nil {
		t.Fatal("Extract succeeded, want the 404 from following the cursor past the empty page")
	}
	if got := strings.Join(*params, ","); got != ",s1,s2" {
		t.Fatalf("scroll params=%q, want \",s1,s2\" (cursor followed past the empty page)", got)
	}
}

// Strict cursor pagination reads the cursor envelope itself instead of calling
// the paginator, so stop_on_empty must also end the walk there.
func TestStrictCursorStopOnEmptyEndsWalkOnEmptyPage(t *testing.T) {
	api, params := scrollAPI(t, map[string]string{
		"":   `{"data":[{"id":"c1"}],"scroll_param":"s1","has_more":true}`,
		"s1": `{"data":[],"scroll_param":"s2","has_more":true}`,
	})
	manifest := strings.Replace(scrollTestManifest, "        stop_on_empty: true\n",
		"        more: has_more\n        strict: true\n        stop_on_empty: true\n", 1)
	if manifest == scrollTestManifest {
		t.Fatal("fixture did not add strict")
	}
	ids, err := extractScroll(t, manifest, api.URL)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if got := strings.Join(*params, ","); got != ",s1" {
		t.Fatalf("scroll params=%q, want \",s1\" (no request after the empty page)", got)
	}
	if strings.Join(ids, ",") != "c1" {
		t.Fatalf("ids=%v, want [c1]", ids)
	}
}

// The empty final page can repeat the previous cursor or drop it. With strict
// and stop_on_empty, the walk ends on the empty page before the cursor is
// validated, so neither case is reported as a cursor error.
func TestStrictCursorStopOnEmptyIgnoresCursorOnEmptyPage(t *testing.T) {
	manifest := strings.Replace(scrollTestManifest, "        stop_on_empty: true\n",
		"        more: has_more\n        strict: true\n        stop_on_empty: true\n", 1)
	if manifest == scrollTestManifest {
		t.Fatal("fixture did not add strict")
	}
	for name, last := range map[string]string{
		"repeated cursor": `{"data":[],"scroll_param":"s1","has_more":true}`,
		"missing cursor":  `{"data":[],"has_more":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			api, params := scrollAPI(t, map[string]string{
				"":   `{"data":[{"id":"c1"}],"scroll_param":"s1","has_more":true}`,
				"s1": last,
			})
			ids, err := extractScroll(t, manifest, api.URL)
			if err != nil {
				t.Fatalf("Extract: %v", err)
			}
			if got := strings.Join(*params, ","); got != ",s1" {
				t.Fatalf("scroll params=%q, want \",s1\"", got)
			}
			if strings.Join(ids, ",") != "c1" {
				t.Fatalf("ids=%v, want [c1]", ids)
			}
		})
	}
}

// With strict and stop_on_empty, a records array whose items all decode to no
// records, such as [null], is not an empty page: the walk must follow the
// cursor instead of ending early and dropping the pages after it.
func TestStrictCursorStopOnEmptyContinuesPastNullOnlyPage(t *testing.T) {
	manifest := strings.Replace(scrollTestManifest, "        stop_on_empty: true\n",
		"        more: has_more\n        strict: true\n        stop_on_empty: true\n", 1)
	if manifest == scrollTestManifest {
		t.Fatal("fixture did not add strict")
	}
	api, params := scrollAPI(t, map[string]string{
		"":   `{"data":[{"id":"c1"}],"scroll_param":"s1","has_more":true}`,
		"s1": `{"data":[null],"scroll_param":"s2","has_more":true}`,
		"s2": `{"data":[{"id":"c2"}],"scroll_param":"s3","has_more":false}`,
	})
	ids, err := extractScroll(t, manifest, api.URL)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "c1,c2" {
		t.Fatalf("ids=%v, want [c1 c2]", ids)
	}
	if strings.Join(*params, ",") != ",s1,s2" {
		t.Fatalf("scroll params=%v, want [\"\" s1 s2]", *params)
	}
}

// With strict and stop_on_empty, only an empty records array ends the walk. A
// page with missing or null records is a malformed envelope and still fails
// the strict cursor check instead of ending the walk quietly.
func TestStrictCursorStopOnEmptyRejectsMissingRecords(t *testing.T) {
	manifest := strings.Replace(scrollTestManifest, "        stop_on_empty: true\n",
		"        more: has_more\n        strict: true\n        stop_on_empty: true\n", 1)
	if manifest == scrollTestManifest {
		t.Fatal("fixture did not add strict")
	}
	for name, last := range map[string]string{
		"missing records": `{"scroll_param":"s2","has_more":true}`,
		"null records":    `{"data":null,"scroll_param":"s2","has_more":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			api, _ := scrollAPI(t, map[string]string{
				"":   `{"data":[{"id":"c1"}],"scroll_param":"s1","has_more":true}`,
				"s1": last,
			})
			_, err := extractScroll(t, manifest, api.URL)
			if err == nil || !strings.Contains(err.Error(), "invalid response cursor envelope") {
				t.Fatalf("Extract err=%v, want invalid response cursor envelope", err)
			}
		})
	}
}

// Without strict, missing or null records and arrays that decode to no records
// are not an empty array either: the walk follows the cursor instead of ending
// quietly and dropping the pages after it. Discovery pages the same way.
func TestCursorStopOnEmptyContinuesPastPagesWithoutAnEmptyArray(t *testing.T) {
	for name, middle := range map[string]string{
		"null-only array": `{"data":[null],"scroll_param":"s2"}`,
		"missing records": `{"scroll_param":"s2"}`,
		"null records":    `{"data":null,"scroll_param":"s2"}`,
	} {
		pages := map[string]string{
			"":   `{"data":[{"id":"c1"}],"scroll_param":"s1"}`,
			"s1": middle,
			"s2": `{"data":[{"id":"c2"}],"scroll_param":"s3"}`,
			"s3": `{"data":[],"scroll_param":"s4"}`,
		}
		for mode, walk := range map[string]func(*testing.T, string, string) ([]string, error){
			"extract": extractScroll, "discover": discoverScroll,
		} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				api, params := scrollAPI(t, pages)
				ids, err := walk(t, scrollTestManifest, api.URL)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Join(ids, ","); got != "c1,c2" {
					t.Fatalf("ids=%q, want \"c1,c2\"", got)
				}
				if got := strings.Join(*params, ","); got != ",s1,s2,s3" {
					t.Fatalf("scroll params=%q, want \",s1,s2,s3\"", got)
				}
			})
		}
	}
}

func discoverScroll(t *testing.T, manifest, baseURL string) ([]string, error) {
	t.Helper()
	src := NewManifest([]byte(strings.Replace(manifest,
		"base_url: https://example.com", "base_url: "+baseURL, 1) + `
discovery:
  mode: dynamic
  resources:
    - from: companies
      map: {kind: company, id: id, name: id}
`))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	found, err := src.Discover(t.Context(), filament.DiscoverOpts{})
	var ids []string
	for _, res := range found.Resources {
		ids = append(ids, res.Name)
	}
	return ids, err
}
