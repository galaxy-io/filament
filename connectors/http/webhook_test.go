package httpapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/telemetry"
	"github.com/galaxy-io/filament/webhooks/inbox"
	"github.com/galaxy-io/filament/webhooks/stream"
)

const webhookManifest = `version: 1
name: hooks
display_name: Hooks
description: Webhook fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
webhook:
  verifier: {profile: standard_webhooks}
resources:
  - name: events
    path: /events
    primary_key: [uuid]
    fields: {uuid: string, event: string}
  - name: events_webhook
    mode: webhook
    primary_key: [uuid]
    fields:
      uuid: {path: event.uuid, type: string}
      event: {path: event.event, type: string}
  - name: batch_webhook
    mode: webhook
    records: $.batch
    primary_key: [uuid]
    fields: {uuid: string, event: string, at: {type: timestamptz, nullable: true}}
`

func configuredWebhookSource(t *testing.T, ingestion string) *Source {
	t.Helper()
	src := NewManifest([]byte(webhookManifest))
	if src.manifestErr != nil {
		t.Fatal(src.manifestErr)
	}
	if err := src.Configure(context.Background(), filament.NewConfig(map[string]any{"ingestion": ingestion})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

func TestWebhookResourcesDiscoveredOnlyWhenEnabled(t *testing.T) {
	ctx := context.Background()
	names := func(src *Source) map[string]map[string]string {
		res, err := src.Discover(ctx, filament.DiscoverOpts{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]string{}
		for _, r := range res.Resources {
			out[r.Name] = r.Metadata
		}
		return out
	}
	off := names(configuredWebhookSource(t, filament.IngestionAPI))
	if _, ok := off["events_webhook"]; ok || len(off) != 1 {
		t.Fatalf("webhooks off discovered %v", off)
	}
	on := names(configuredWebhookSource(t, filament.IngestionBoth))
	live := on["events_webhook"]
	if live[filament.ResourceMetaIngress] != filament.ResourceIngressWebhook {
		t.Fatalf("events_webhook metadata = %v", live)
	}
	if on["events"][filament.ResourceMetaIngress] != "" || len(on) != 3 {
		t.Fatalf("webhooks on discovered %v", on)
	}
	only := names(configuredWebhookSource(t, filament.IngestionWebhooks))
	if _, ok := only["events"]; ok || len(only) != 2 {
		t.Fatalf("webhooks only discovered %v", only)
	}
}

func TestWebhookResourcesStayOutOfBoundedRuns(t *testing.T) {
	src := configuredWebhookSource(t, filament.IngestionBoth)
	err := src.Extract(context.Background(), &collectSink{}, filament.ExtractOpts{Resources: []string{"events_webhook"}})
	if err == nil || !strings.Contains(err.Error(), "continuous pipeline") {
		t.Fatalf("bounded extract of a webhook resource: %v", err)
	}
}

func TestWebhookPlanReplicationStream(t *testing.T) {
	src := NewManifest([]byte(webhookManifest))
	request := func(ingestion string, resources ...string) filament.ReplicationStreamPlanningRequest {
		return filament.ReplicationStreamPlanningRequest{
			Execution: filament.ExecutionContinuous, ReplicationStreamID: "stream-1", SourceConnectionID: "source-1",
			Config: filament.NewConfig(map[string]any{"ingestion": ingestion}), Resources: resources,
		}
	}
	if _, err := src.PlanReplicationStream(request(filament.IngestionAPI, "events_webhook")); err == nil {
		t.Fatal("planned with webhooks off")
	}
	if _, err := src.PlanReplicationStream(request(filament.IngestionBoth, "events")); err == nil {
		t.Fatal("planned an API resource as a stream")
	}
	plan, err := src.PlanReplicationStream(request(filament.IngestionWebhooks, "events_webhook"))
	if err != nil || plan.ConsumerName != "webhook-stream-1" {
		t.Fatalf("plan %#v, err %v", plan, err)
	}
	if got := src.Spec().Webhook.Resources; len(got) != 2 || got[0] != "events_webhook" || got[1] != "batch_webhook" {
		t.Fatalf("webhook spec resources = %v", got)
	}
	if New().Spec().Stream != nil || New().Spec().Webhook != nil {
		t.Fatal("the generic manifest-path source advertises webhooks")
	}
}

func TestWebhookDeliveriesProjectLikeResponses(t *testing.T) {
	src := configuredWebhookSource(t, filament.IngestionBoth)
	sink := &collectSink{}
	rows := newRowSink(context.Background(), src, sink)
	err := src.writeDeliveries(context.Background(), rows, []stream.Delivery{
		{Delivery: inbox.Delivery{ID: "d1", Resource: "events_webhook", Body: []byte(`{"event":{"uuid":"u1","event":"$pageview"},"person":{}}`)}},
		{Delivery: inbox.Delivery{ID: "d2", Resource: "batch_webhook", Body: []byte(`{"batch":[{"uuid":"u2","event":"a"},{"uuid":"u3","event":"b"}]}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, rec := range sink.records {
		var row map[string]any
		if err := json.Unmarshal(rec.Data, &row); err != nil {
			t.Fatal(err)
		}
		got[rec.Resource+"/"+rec.ID] = row["event"].(string)
	}
	want := map[string]string{"events_webhook/u1": "$pageview", "batch_webhook/u2": "a", "batch_webhook/u3": "b"}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for key, event := range want {
		if got[key] != event {
			t.Fatalf("rows = %v, want %v", got, want)
		}
	}
}

// A webhook field with a delivery key reads what Filament recorded about the
// delivery, so a header-only provider ID can key the row. The body is left
// alone: its own delivery object stays readable by path and in the remainder.
func TestWebhookFieldsReadDeliveryMetadata(t *testing.T) {
	ctx := context.Background()
	src := NewManifest([]byte(`version: 1
name: forms
display_name: Forms
description: Delivery metadata fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
connection: {base_url: https://example.com}
webhook:
  verifier: {profile: standard_webhooks}
resources:
  - name: orders
    path: /orders
    primary_key: [id]
    fields: {id: string}
  - name: submissions_webhook
    mode: webhook
    records: $.items
    primary_key: [event_id]
    fields:
      submission_id: {delivery: provider_id, type: string}
      delivery_id: {delivery: id, type: string}
      received_at: {delivery: received_at, type: timestamptz}
      event_id: string
      email: string
      carrier: {path: delivery.carrier, type: string}
      raw: {path: $, type: json, mode: remainder}
`))
	if src.manifestErr != nil {
		t.Fatal(src.manifestErr)
	}
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"ingestion": filament.IngestionBoth})); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(ctx) })

	sink := &collectSink{}
	accepted := time.Date(2026, 12, 13, 10, 30, 0, 123000000, time.UTC)
	err := src.writeDeliveries(ctx, newRowSink(ctx, src, sink), []stream.Delivery{{Delivery: inbox.Delivery{
		ID: "d1", ProviderDeliveryID: "sub_42", AcceptedAt: accepted, Resource: "submissions_webhook",
		Body: []byte(`{"items":[
			{"event_id":"event-1","email":"ada@example.com","delivery":{"carrier":"ups","id":"from-body"}},
			{"event_id":"event-2","email":"bob@example.com","delivery":{"carrier":"dhl"},"extra":1}]}`),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(sink.records) != 2 {
		t.Fatalf("rows = %d, want 2", len(sink.records))
	}
	for i, want := range []struct{ id, email, carrier string }{{"event-1", "ada@example.com", "ups"}, {"event-2", "bob@example.com", "dhl"}} {
		var row struct {
			SubmissionID string         `json:"submission_id"`
			DeliveryID   string         `json:"delivery_id"`
			ReceivedAt   string         `json:"received_at"`
			Email        string         `json:"email"`
			Carrier      string         `json:"carrier"`
			Raw          map[string]any `json:"raw"`
		}
		if err := json.Unmarshal(sink.records[i].Data, &row); err != nil {
			t.Fatal(err)
		}
		// Every record of one delivery carries the same metadata.
		if row.SubmissionID != "sub_42" || row.DeliveryID != "d1" || row.Email != want.email || row.Carrier != want.carrier {
			t.Fatalf("row %d = %s", i, sink.records[i].Data)
		}
		if got, err := time.Parse(time.RFC3339Nano, row.ReceivedAt); err != nil || !got.Equal(accepted) {
			t.Fatalf("row %d received_at = %q, want %s", i, row.ReceivedAt, accepted)
		}
		if sink.records[i].ID != want.id {
			t.Fatalf("row %d key = %q, want %q", i, sink.records[i].ID, want.id)
		}
	}
	var first struct {
		Raw map[string]any `json:"raw"`
	}
	_ = json.Unmarshal(sink.records[0].Data, &first)
	// The remainder drops only what a path projected, never delivery metadata.
	if body, _ := first.Raw["delivery"].(map[string]any); body["id"] != "from-body" || body["carrier"] != nil {
		t.Fatalf("remainder = %v, want the unprojected delivery.id kept", first.Raw)
	}
}

// A delivery that does not decode as its resource is rejected and counted,
// whole, and the deliveries after it are still written.
func TestWebhookUndecodableDeliveriesAreSkipped(t *testing.T) {
	src := configuredWebhookSource(t, filament.IngestionBoth)
	counted := &countingBackend{counts: map[string]float64{}}
	src.SetWebhookInbox(nil, telemetry.New(counted))
	sink := &collectSink{}
	rows := newRowSink(context.Background(), src, sink)
	err := src.writeDeliveries(context.Background(), rows, []stream.Delivery{
		{Delivery: inbox.Delivery{ID: "d1", Resource: "events", Body: []byte(`{}`)}},
		{Delivery: inbox.Delivery{ID: "d2", Resource: "events_webhook", Body: []byte(`not json`)}},
		// The first record is valid and the second has a bad timestamp, so
		// neither is written.
		{Delivery: inbox.Delivery{ID: "d3", Resource: "batch_webhook", Body: []byte(`{"batch":[{"uuid":"u1","event":"a"},{"uuid":"u2","event":"b","at":"yesterday"}]}`)}},
		{Delivery: inbox.Delivery{ID: "d4", Resource: "batch_webhook", Body: []byte(`{"batch":[{"uuid":"u3","event":"c","at":"2026-11-16T00:00:00Z"}]}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sink.records) != 1 || sink.records[0].ID != "u3" {
		t.Fatalf("rows = %+v, want only u3", sink.records)
	}
	const rejected = "filament.webhook.rejections"
	resources := []string{"events", "events_webhook", "batch_webhook"}
	if len(counted.counts) != len(resources) {
		t.Fatalf("counts = %v, want one per resource in %v", counted.counts, resources)
	}
	for _, resource := range resources {
		if got := counted.counts[rejected+","+resource]; got != 1 {
			t.Fatalf("%s for %s = %v, want 1", rejected, resource, got)
		}
	}
}

// countingBackend counts what counters are told, by metric name and attribute values.
type countingBackend struct{ counts map[string]float64 }

func (b *countingBackend) Counter(d telemetry.Desc) telemetry.Counter {
	return countingCounter{b, d.Name}
}
func (*countingBackend) Histogram(telemetry.Desc) telemetry.Histogram { return discarded{} }
func (*countingBackend) Gauge(telemetry.Desc) telemetry.Gauge         { return discarded{} }

type countingCounter struct {
	b    *countingBackend
	name string
}

func (c countingCounter) Add(_ context.Context, v float64, values ...string) {
	c.b.counts[strings.Join(append([]string{c.name}, values...), ",")] += v
}

type discarded struct{}

func (discarded) Observe(context.Context, float64, ...string) {}
func (discarded) Set(context.Context, float64, ...string)     {}

// A manifest that only receives webhooks makes no requests. It needs no
// connection block, offers no ingestion choice, and every connection of its
// source receives webhooks, whatever its config says.
func TestWebhookOnlyManifest(t *testing.T) {
	ctx := context.Background()
	src := NewManifest([]byte(`version: 1
name: hooks_only
display_name: Hooks only
description: Webhook-only fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
webhook:
  verifier: {profile: standard_webhooks}
resources:
  - name: events_webhook
    mode: webhook
    primary_key: [id]
    fields: {id: string}
`))
	if src.manifestErr != nil {
		t.Fatal(src.manifestErr)
	}
	spec := src.Spec()
	if spec.Webhook == nil || spec.Webhook.IngestionField != "" || !spec.Webhook.Enabled(filament.NewConfig(nil)) {
		t.Fatalf("webhook spec = %+v, want webhooks for every connection", spec.Webhook)
	}
	for _, field := range spec.Config.Fields {
		if field.Name == manifest.IngestionField {
			t.Fatal("webhook-only source offers an ingestion choice")
		}
	}
	// With no bounded policies the server offers only a stream.
	if len(spec.Modes) != 0 || len(spec.SourcePolicies) != 0 || spec.Stream == nil {
		t.Fatalf("webhook-only spec modes %v policies %v stream %v, want a stream only", spec.Modes, spec.SourcePolicies, spec.Stream)
	}
	if mixed := NewManifest([]byte(webhookManifest)).Spec(); len(mixed.SourcePolicies) == 0 || mixed.Stream == nil {
		t.Fatalf("mixed manifest policies %v stream %v, want bounded and stream", mixed.SourcePolicies, mixed.Stream)
	}
	// A stale ingestion value cannot turn the connection into an API reader.
	for _, cfg := range []filament.Config{
		filament.NewConfig(map[string]any{}),
		filament.NewConfig(map[string]any{"ingestion": filament.IngestionAPI}),
	} {
		if err := src.Validate(cfg); err != nil {
			t.Fatalf("validate: %v", err)
		}
		if err := src.TestConnection(ctx, cfg); err != nil {
			t.Fatalf("connection test: %v", err)
		}
		if err := src.Configure(ctx, cfg); err != nil {
			t.Fatalf("configure: %v", err)
		}
		res, err := src.Discover(ctx, filament.DiscoverOpts{})
		if err != nil || len(res.Resources) != 1 || res.Resources[0].Name != "events_webhook" {
			t.Fatalf("discover = %+v, %v", res.Resources, err)
		}
		plan, err := src.PlanReplicationStream(filament.ReplicationStreamPlanningRequest{
			Execution: filament.ExecutionContinuous, ReplicationStreamID: "stream-1", SourceConnectionID: "source-1",
			Config: cfg, Resources: []string{"events_webhook"},
		})
		if err != nil || plan.ConsumerName != "webhook-stream-1" {
			t.Fatalf("plan stream = %#v, %v", plan, err)
		}
		err = src.Extract(ctx, &collectSink{}, filament.ExtractOpts{})
		if err == nil || !strings.Contains(err.Error(), "reads only webhooks") || strings.Contains(err.Error(), "ingestion") {
			t.Fatalf("extract: %v", err)
		}
	}
}

// A connection that reads only webhooks needs none of the manifest's API
// config, makes no probe request, and cannot run API resources.
// The manifest-path source cannot receive webhooks, so a manifest with only
// webhook resources would leave it with nothing to read.
func TestManifestPathSourceRejectsWebhookOnlyManifest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifest.yaml")
	if err := os.WriteFile(path, []byte(`version: 1
name: hooks_only
display_name: Hooks only
description: Webhook-only fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
webhook:
  verifier: {profile: standard_webhooks}
resources:
  - name: events_webhook
    mode: webhook
    fields: {id: string}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New().Configure(context.Background(), filament.NewConfig(map[string]any{"manifest_path": path}))
	if err == nil || !strings.Contains(err.Error(), "only webhook resources") {
		t.Fatalf("configure: %v", err)
	}
}

func TestWebhookOnlyConnectionNeedsNoAPIConfig(t *testing.T) {
	ctx := context.Background()
	src := catalogSource(t, "posthog@unversioned")
	if err := src.Validate(filament.NewConfig(map[string]any{})); err == nil {
		t.Fatal("API connection validated without api_key")
	}
	webhooksOnly := filament.NewConfig(map[string]any{"ingestion": filament.IngestionWebhooks})
	if err := src.Validate(webhooksOnly); err != nil {
		t.Fatalf("webhook-only validate: %v", err)
	}
	if err := src.TestConnection(ctx, webhooksOnly); err != nil {
		t.Fatalf("webhook-only connection test: %v", err)
	}
	if err := src.Configure(ctx, webhooksOnly); err != nil {
		t.Fatalf("webhook-only configure: %v", err)
	}
	res, err := src.Discover(ctx, filament.DiscoverOpts{})
	if err != nil || len(res.Resources) != 1 || res.Resources[0].Name != "events_webhook" {
		t.Fatalf("webhook-only discover = %+v, %v", res.Resources, err)
	}
	err = src.Extract(ctx, &collectSink{}, filament.ExtractOpts{Resources: []string{"events"}})
	if err == nil || !strings.Contains(err.Error(), "reads only webhooks") {
		t.Fatalf("webhook-only extract: %v", err)
	}
	for _, field := range src.Spec().Config.Fields {
		if field.Scope == filament.ScopePipeline && field.VisibleWhen != nil {
			t.Fatalf("pipeline field %s depends on the connection's ingestion field", field.Name)
		}
	}
	if !src.Spec().Webhook.Enabled(webhooksOnly) || src.Spec().Webhook.Enabled(filament.NewConfig(map[string]any{})) {
		t.Fatal("spec ingestion does not follow the connection config")
	}
}

// Metronome creates each webhook's signing secret, so its spec says so and
// Filament does not mint one. PostHog accepts the key Filament generates.
func TestCatalogWebhookSecretIssuer(t *testing.T) {
	if got := catalogSource(t, "metronome@v2").Spec().Webhook.SecretIssuer; got != filament.WebhookSecretProvider {
		t.Fatalf("metronome secret issuer = %q", got)
	}
	if got := catalogSource(t, "posthog@unversioned").Spec().Webhook; got.ProviderIssuesSecret() {
		t.Fatalf("posthog secret issuer = %q", got.SecretIssuer)
	}
}
