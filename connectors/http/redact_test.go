package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
)

const querySecretManifest = `
version: 1
name: query_secret
display_name: Query secret
description: Query secret redaction fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
config:
  api_key: {type: secret, required: true}
  region: {type: string}
defaults:
  query:
    api_key: "{{ config.api_key }}"
    region: "{{ config.region }}"
connection:
  base_url: %BASE%
resources:
  - name: items
    path: /items
    primary_key: [id]
    response:
      records: $.items
      pagination: none
    fields:
      id: string
`

func querySecretSource(t *testing.T, baseURL string) *Source {
	t.Helper()
	src := NewManifest([]byte(strings.Replace(querySecretManifest, "%BASE%", baseURL, 1)))
	cfg := filament.NewConfig(map[string]any{"api_key": "sekret-key-123", "region": "us-east"})
	if err := src.Configure(context.Background(), cfg); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

func TestHTTPErrorRedactsSecretQueryParams(t *testing.T) {
	var gotKey string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.URL.Query().Get("api_key")
		http.Error(w, `{"error":"bad request"}`, http.StatusBadRequest)
	}))
	defer api.Close()

	src := querySecretSource(t, api.URL)
	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}, Parallelism: 1})
	if err == nil {
		t.Fatal("extract succeeded, want HTTP 400 error")
	}
	if gotKey != "sekret-key-123" {
		t.Fatalf("api_key sent = %q, want the configured secret", gotKey)
	}
	msg := err.Error()
	if strings.Contains(msg, "sekret-key-123") {
		t.Fatalf("error leaks secret: %s", msg)
	}
	if !strings.Contains(msg, "api_key=REDACTED") || !strings.Contains(msg, "region=us-east") {
		t.Fatalf("error = %s, want masked api_key and untouched region", msg)
	}
}

func TestHTTPErrorRedactsSecretInResponseBody(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"JSON message", `{"errors":[{"message":"invalid api_key sekret-key-123"}]}`},
		{"plain text", `invalid api_key sekret-key-123`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer api.Close()
			src := querySecretSource(t, api.URL)
			var sink collectSink
			err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}, Parallelism: 1})
			if err == nil || strings.Contains(err.Error(), "sekret-key-123") || !strings.Contains(err.Error(), "REDACTED") {
				t.Fatalf("response error = %v, want secret redacted", err)
			}
		})
	}
}

func TestHTTPErrorRedactsOverlappingSecrets(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("invalid api_key sekret-key-123"))
	}))
	defer api.Close()

	manifest := strings.Replace(querySecretManifest, "%BASE%", api.URL, 1)
	manifest = strings.Replace(manifest, "  region: {type: string}", "  short_key: {type: secret}\n  region: {type: string}", 1)
	src := NewManifest([]byte(manifest))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{
		"api_key": "sekret-key-123", "short_key": "sekret", "region": "us-east",
	})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(t.Context()) }()
	// Secret config values come from a map, whose iteration order can vary.
	for range 20 {
		var sink collectSink
		err := src.Extract(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}, Parallelism: 1})
		if err == nil || strings.Contains(err.Error(), "-key-123") || !strings.Contains(err.Error(), "REDACTED") {
			t.Fatalf("response error = %v, want complete secret redaction", err)
		}
	}
}

func TestHTTPErrorRedactsJSONEscapedSecret(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid sekret\"key"}`))
	}))
	defer api.Close()

	src := NewManifest([]byte(strings.Replace(querySecretManifest, "%BASE%", api.URL, 1)))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{
		"api_key": `sekret"key`, "region": "us-east",
	})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(t.Context()) }()
	var sink collectSink
	err := src.Extract(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}, Parallelism: 1})
	if err == nil || strings.Contains(err.Error(), `sekret\"key`) || !strings.Contains(err.Error(), "REDACTED") {
		t.Fatalf("response error = %v, want JSON-escaped secret redacted", err)
	}
}

func TestStreamErrorRedactsSecretInResponseBody(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("invalid api_key sekret-key-123"))
	}))
	defer api.Close()

	manifest := strings.Replace(querySecretManifest, "%BASE%", api.URL, 1)
	manifest = strings.Replace(manifest, "    primary_key: [id]\n    response:", "    mode: stream\n    primary_key: [id]\n    stream:\n      type: ndjson\n    response:", 1)
	src := NewManifest([]byte(manifest))
	if err := src.Configure(t.Context(), filament.NewConfig(map[string]any{"api_key": "sekret-key-123", "region": "us-east"})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(t.Context()) }()
	var sink collectSink
	err := src.Extract(t.Context(), &sink, filament.ExtractOpts{Resources: []string{"items"}, Parallelism: 1})
	if err == nil || strings.Contains(err.Error(), "sekret-key-123") || !strings.Contains(err.Error(), "REDACTED") {
		t.Fatalf("stream response error = %v, want secret redacted", err)
	}
}

func TestTransportErrorRedactsSecretQueryParams(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	baseURL := api.URL
	api.Close()

	src := querySecretSource(t, baseURL)
	var sink collectSink
	err := src.Extract(context.Background(), &sink, filament.ExtractOpts{Resources: []string{"items"}, Parallelism: 1})
	if err == nil {
		t.Fatal("extract succeeded against a closed server")
	}
	if msg := err.Error(); strings.Contains(msg, "sekret-key-123") || !strings.Contains(msg, "api_key=REDACTED") {
		t.Fatalf("transport error = %s, want masked api_key", msg)
	}
}

func TestRedactURLLeavesURLsWithoutSecretsAlone(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	src := querySecretSource(t, api.URL)
	u, _ := http.NewRequest(http.MethodGet, "https://user:pw@example.com/x?region=us-east&page=2", nil)
	if got, want := src.connector.redactURL(u.URL), u.URL.Redacted(); got != want {
		t.Fatalf("redactURL = %q, want %q", got, want)
	}
}

func TestRedactURLMasksSecretsQueryParsingDrops(t *testing.T) {
	src := querySecretSource(t, "https://example.com")
	// url.Query skips pairs containing ';', so a value-based mask would miss this.
	u := &url.URL{Scheme: "https", Host: "example.com", Path: "/next", RawQuery: "api_key=sekret-key-123;x&page=2"}
	if got := src.connector.redactURL(u); strings.Contains(got, "sekret-key-123") || !strings.Contains(got, "page=2") {
		t.Fatalf("redactURL = %q, want secret masked and page kept", got)
	}
}

func TestRedactURLMasksEscapedSecrets(t *testing.T) {
	src := querySecretSource(t, "https://example.com")
	src.connector.creds["api_key"] = "a b+c/d"
	q := url.Values{"api_key": {"a b+c/d"}}
	u := &url.URL{Scheme: "https", Host: "example.com", Path: "/items", RawQuery: q.Encode()}
	if got := src.connector.redactURL(u); strings.Contains(got, url.QueryEscape("a b+c/d")) || !strings.Contains(got, "api_key=REDACTED") {
		t.Fatalf("redactURL = %q, want escaped secret masked", got)
	}
}

func TestRedactTextJSONAlternateEscapes(t *testing.T) {
	src := querySecretSource(t, "https://example.com")
	for _, tc := range []struct{ secret, body string }{
		{`sekret"&key`, `{"error":"invalid sekret\"&key"}`},
		{`sekret/key`, `{"error":"invalid sekret\/key"}`},
		{`sekret-key`, `{"error":"invalid \u0073ekret-key"}`},
	} {
		src.connector.creds["api_key"] = tc.secret
		got := src.connector.redactText(tc.body)
		if strings.Contains(got, "sekret") || !strings.Contains(got, redactedValue) {
			t.Fatalf("redactText(%q) = %q, want secret masked", tc.body, got)
		}
	}
}

func TestRedactTextPercent20Secret(t *testing.T) {
	src := querySecretSource(t, "https://example.com")
	src.connector.creds["api_key"] = "secret one+two"
	if got := src.connector.redactText("invalid secret%20one%2Btwo"); got != "invalid "+redactedValue {
		t.Fatalf("redactText = %q, want percent-encoded secret masked", got)
	}
}

func TestRedactFormsOverlappingMatchesAndMarkers(t *testing.T) {
	if got := redactForms("abcdefgh", []string{"abcde", "defgh"}); got != redactedValue {
		t.Fatalf("overlapping secrets = %q, want one masked span", got)
	}
	input := strings.Repeat("E", 1024)
	if got := redactForms(input, []string{"E", "E", "E"}); got != strings.Repeat(redactedValue, 1024) {
		t.Fatalf("short secret produced %d bytes, want %d", len(got), 1024*len(redactedValue))
	}
}

func TestRedactTransportErrorMasksNestedTextAndKeepsChain(t *testing.T) {
	src := querySecretSource(t, "https://example.com")
	cause := fmt.Errorf("failed to parse Location header %q: %w", "http://x/?k=sekret-key-123%", context.DeadlineExceeded)
	err := src.connector.redactTransportError(&url.Error{Op: "Get", URL: "https://example.com/items?api_key=sekret-key-123", Err: cause})
	if strings.Contains(err.Error(), "sekret-key-123") {
		t.Fatalf("transport error leaks secret: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("errors.Is lost the cause: %v", err)
	}
	var urlErr *url.Error
	if !errors.As(err, &urlErr) {
		t.Fatalf("errors.As lost *url.Error: %v", err)
	}
	plain := errors.New("connection refused")
	if got := src.connector.redactTransportError(plain); got != plain {
		t.Fatalf("error without secrets was rewrapped: %v", got)
	}
}
