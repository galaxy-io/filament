package notifier_test

import (
	"encoding/json"
	"testing"

	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/notifier"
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
