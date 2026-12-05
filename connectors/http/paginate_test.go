package httpapi

import (
	"context"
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
