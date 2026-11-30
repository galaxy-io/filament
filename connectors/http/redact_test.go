package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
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
