package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/galaxy-io/filament"
)

const forEachProbeManifest = `
version: 1
name: for_each_probe
display_name: For each probe
description: Connection probe over a for_each_config resource.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
config:
  token: {type: secret, required: true}
  account_ids: {type: string, required: true}
connection:
  base_url: %BASE%
  auth: {bearer: config.token}
resources:
  - name: accounts
    path: "/accounts/{{ parent.account_ids }}"
    for_each_config: account_ids
    primary_key: [id]
    response:
      records: $.items
      pagination: none
    fields:
      id: string
`

func TestConnectionProbeRendersForEachConfigResource(t *testing.T) {
	var path atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path.Store(r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"id":"a1"}]}`))
	}))
	defer api.Close()

	src := NewManifest([]byte(strings.Replace(forEachProbeManifest, "%BASE%", api.URL, 1)))
	cfg := filament.NewConfig(map[string]any{"token": "t", "account_ids": " a1 , a2"})
	if err := src.TestConnection(context.Background(), cfg); err != nil {
		t.Fatalf("test connection: %v", err)
	}
	if got, _ := path.Load().(string); got != "/accounts/a1" {
		t.Fatalf("probe path = %q, want the first configured value /accounts/a1", got)
	}
}

func TestConnectionProbeRejectsEmptyForEachConfigList(t *testing.T) {
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer api.Close()

	src := NewManifest([]byte(strings.Replace(forEachProbeManifest, "%BASE%", api.URL, 1)))
	cfg := filament.NewConfig(map[string]any{"token": "t", "account_ids": " , "})
	err := src.TestConnection(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "account_ids has no values") {
		t.Fatalf("test connection error = %v, want one naming account_ids", err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("probe sent %d requests for an empty list, want 0", got)
	}
}
