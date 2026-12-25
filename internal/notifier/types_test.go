package notifier_test

import (
	"encoding/json"
	"testing"
	"time"

	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/notifier"
	"github.com/galaxy-io/filament/schema"
)

func TestWebhookQuarantineSummaryDistinguishesEmptyFromUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name  string
		total []events.RowQuarantineSummary
		want  string
	}{
		{name: "unavailable"},
		{name: "empty", total: []events.RowQuarantineSummary{}, want: "[]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := events.Envelope{Tenant: "tenant", Run: "run"}
			for _, fact := range []events.Fact{
				events.NewFact(events.RunCompleted, env, events.RunCompletedEvent{Quarantined: tc.total}),
				events.NewFact(events.RunPartial, env, events.RunPartialEvent{Quarantined: tc.total}),
				events.NewFact(events.RunPaused, env, events.RunPausedEvent{Committed: true, Quarantined: tc.total}),
			} {
				raw, err := notifier.Project(fact)
				if err != nil {
					t.Fatal(err)
				}
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(raw, &payload); err != nil {
					t.Fatal(err)
				}
				if got := string(payload["quarantined"]); got != tc.want {
					t.Fatalf("%s quarantine totals = %q, want %q", fact.Name, got, tc.want)
				}
			}
		})
	}
}

func TestNotificationTypeRoundTrip(t *testing.T) {
	label, err := notifier.NotificationTypeLabel(ingestionv1.NotificationType_NOTIFICATION_TYPE_WEBHOOK)
	if err != nil || label != "webhook" {
		t.Fatalf("NotificationTypeLabel() = %q, %v", label, err)
	}
	parsed, err := notifier.ParseNotificationType(label)
	if err != nil || parsed != ingestionv1.NotificationType_NOTIFICATION_TYPE_WEBHOOK {
		t.Fatalf("ParseNotificationType() = %d, %v", parsed, err)
	}
}

func TestNotificationTypeRejectsInvalidValues(t *testing.T) {
	for _, value := range []ingestionv1.NotificationType{
		ingestionv1.NotificationType_NOTIFICATION_TYPE_UNSPECIFIED,
		-1,
		3,
		999,
	} {
		if _, err := notifier.NotificationTypeLabel(value); err == nil {
			t.Errorf("NotificationTypeLabel(%d) accepted invalid type", value)
		}
	}
	for _, label := range []string{"", "unspecified", "event", "WEBHOOK", " webhook", "1"} {
		if _, err := notifier.ParseNotificationType(label); err == nil {
			t.Errorf("ParseNotificationType(%q) accepted invalid label", label)
		}
	}
}

func TestProjectStreamEvents(t *testing.T) {
	env := events.Envelope{Run: "run-1", Resource: "orders", At: time.Date(2026, 12, 22, 14, 2, 0, 0, time.UTC)}
	for _, tc := range []struct {
		fact events.Fact
		want string
	}{
		{
			events.NewFact(events.BatchWritten, env, events.BatchWrittenEvent{Records: 12, Bytes: 340, URI: "s3://bucket/key"}),
			`{"type":"batch.written","run_id":"run-1","resource":"orders","at":"2026-12-22T14:02:00Z","records":12,"bytes":340}`,
		},
		{
			events.NewFact(events.StreamAttemptEnded, events.Envelope{Run: env.Run, At: env.At}, events.StreamAttemptEndedEvent{Error: "connection reset"}),
			`{"type":"stream.attempt_ended","run_id":"run-1","at":"2026-12-22T14:02:00Z","error":"connection reset"}`,
		},
		{
			events.NewFact(events.SchemaDetected, env, events.SchemaDetectedEvent{Side: "sink", Policy: schema.Strict, Changes: []schema.FieldChange{{Kind: schema.AddField, Field: "note"}, {Kind: schema.ChangeKey}}}),
			`{"type":"schema.detected","run_id":"run-1","resource":"orders","at":"2026-12-22T14:02:00Z","side":"sink","policy":"strict","changes":[{"kind":"add_field","field":"note"},{"kind":"key"}]}`,
		},
	} {
		got, err := notifier.Project(tc.fact)
		if err != nil || string(got) != tc.want {
			t.Errorf("Project(%s) = %s, %v\nwant %s", tc.fact.Name, got, err, tc.want)
		}
	}
}

func TestSilent(t *testing.T) {
	for _, tc := range []struct {
		data any
		want bool
	}{
		{events.BatchWrittenEvent{Records: 1}, false},
		{events.BatchWrittenEvent{Bytes: 512}, true},
		{events.StreamAttemptEndedEvent{Error: "connection reset"}, false},
		{events.StreamAttemptEndedEvent{}, true},
		{events.SchemaDetectedEvent{}, false},
		{events.RunStartedEvent{}, false},
	} {
		if got := notifier.Silent(events.Fact{Data: tc.data}); got != tc.want {
			t.Errorf("Silent(%+v) = %t, want %t", tc.data, got, tc.want)
		}
	}
}

func TestContinuousOnly(t *testing.T) {
	for _, d := range notifier.Exported() {
		name := d.Entity + "." + d.Event
		event, err := notifier.ParseEventName(name)
		if err != nil {
			t.Fatalf("ParseEventName(%q) = %v", name, err)
		}
		if got, want := notifier.ContinuousOnly(event), name == "batch.written"; got != want {
			t.Errorf("ContinuousOnly(%s) = %t, want %t", name, got, want)
		}
	}
}
