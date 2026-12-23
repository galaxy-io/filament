package tracker

import (
	"context"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/notifier"
)

type reviewBus struct {
	eventbus.Bus
	facts []events.Fact
	fail  bool
}

func (b *reviewBus) Publish(_ context.Context, _ string, payload any) error {
	if b.fail {
		return context.DeadlineExceeded
	}
	b.facts = append(b.facts, payload.(events.Fact))
	return nil
}

func TestCheckAndRunShareNotification(t *testing.T) {
	ctx := t.Context()
	m, s := mounted(t)
	defer s.Close()
	bus := &reviewBus{}
	m.bus = bus
	if _, err := s.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "p", TenantId: "t", Name: "test"}); err != nil {
		t.Fatal(err)
	}
	v, err := s.CreatePipelineVersion(ctx, "t", "p", &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatal(err)
	}
	r := filament.SchemaRevision{Resource: "orders", Outcome: "pending approval"}
	check := events.SchemaCheckedEvent{PipelineID: "p", VersionID: v.Id, Review: filament.SchemaReview{CheckID: "probe", Route: "route/a/b", SourceID: "src", SinkID: "dst", Revision: r}}
	env := events.Envelope{Run: "probe", Tenant: "t", Resource: "orders"}
	m.bus = nil
	deliver(t, m, 1, events.SchemaChecked, env, check)
	m.bus = bus
	bus.fail = true
	if err := m.onFact(ctx, fakeMsg{fact: events.NewFact(events.SchemaChecked, env, check), seq: 1}); err == nil {
		t.Fatal("publish failure swallowed")
	}
	// A newer check for the same open review may arrive before redelivery.
	deliver(t, m, 2, events.SchemaChecked, env, check)
	bus.fail = false
	deliver(t, m, 1, events.SchemaChecked, env, check)
	if len(bus.facts) != 1 {
		t.Fatal(bus.facts)
	}
	body, err := notifier.Project(bus.facts[0])
	if err != nil || !strings.Contains(string(body), "check_id") || strings.Contains(string(body), "run_id") {
		t.Fatalf("notification %s %v", body, err)
	}
	if err := s.SaveRun(ctx, filament.RunState{Tenant: "t", Run: "r", Status: filament.RunCompleted, Request: filament.RunRequest{Tenant: "t", PipelineID: "p", PipelineVersionID: v.Id, CheckpointRoute: "route/a/b", SourceConnectionID: "src", SinkConnectionID: "dst"}}); err != nil {
		t.Fatal(err)
	}
	env.Run = "r"
	r.Changes = []string{"Sink add field"}
	deliver(t, m, 3, events.SchemaRevision, env, events.SchemaRevisionEvent(r))
	if len(bus.facts) != 1 {
		t.Fatal("duplicate alert", bus.facts)
	}
}

func TestReviewOpensOneNotification(t *testing.T) {
	ctx := t.Context()
	tracker, s := mounted(t)
	defer s.Close()
	bus := &reviewBus{}
	tracker.bus = bus
	if _, err := s.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "p", TenantId: "t", Name: "test"}); err != nil {
		t.Fatal(err)
	}
	v, err := s.CreatePipelineVersion(ctx, "t", "p", &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatal(err)
	}
	for i, run := range []filament.RunID{"a", "b"} {
		if err := s.SaveRun(ctx, filament.RunState{Tenant: "t", Run: run, Status: filament.RunCompleted, Request: filament.RunRequest{Tenant: "t", PipelineID: "p", PipelineVersionID: v.Id, CheckpointRoute: "route/a/b", SourceConnectionID: "src", SinkConnectionID: "dst"}}); err != nil {
			t.Fatal(err)
		}
		fact := events.NewFact(events.SchemaRevision, events.Envelope{Tenant: "t", Run: run, Resource: "invoices"}, events.SchemaRevisionEvent{Resource: "invoices", Outcome: "pending approval", Policy: "review"})
		if i == 0 {
			bus.fail = true
			if err := tracker.onFact(ctx, fakeMsg{fact: fact, seq: 1}); err == nil {
				t.Fatal("publish failure swallowed")
			}
			bus.fail = false
		}
		if err := tracker.onFact(ctx, fakeMsg{fact: fact, seq: uint64(i + 1)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(bus.facts) != 1 || bus.facts[0].Name != "schema.review" || bus.facts[0].Resource != "invoices" {
		t.Fatal(bus.facts)
	}
	if _, err := notifier.Project(bus.facts[0]); err != nil {
		t.Fatal(err)
	}
}

func TestAwaitingReviewFold(t *testing.T) {
	if !folds(events.ResourceAwaitingReviewEvent{}) {
		t.Fatal("review status dropped")
	}
}
