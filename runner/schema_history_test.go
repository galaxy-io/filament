package runner

import (
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/schema"
)

func TestCertifiedSchemaMatchesReceiptOnce(t *testing.T) {
	bus := inproc.New()
	defer func() { _ = bus.Close() }()
	sub, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	em := newEmitter(t.Context(), bus, nil, "tenant", "run")
	em.prepared = map[string]bool{"items": true, "other": true}
	cfg := ContinuousConfig{events: em, pipelineEvents: &continuousPipelineEvents{emitter: em}}
	for range 2 {
		publishCertified(cfg, nil, []filament.EpochReceipt{{Resource: "items"}})
	}
	for _, want := range []string{events.SchemaVerified.Name(), events.CheckpointSaved.Name(), events.CheckpointSaved.Name()} {
		select {
		case msg := <-sub.C():
			fact, err := events.Decode(msg)
			if err != nil || fact.Name != want || fact.Resource != "items" {
				t.Fatalf("want %s on items, got %v %v", want, fact, err)
			}
			_ = msg.Ack()
		case <-time.After(time.Second):
			t.Fatalf("missing %s", want)
		}
	}
	if !em.prepared["other"] {
		t.Fatal("confirmed a resource outside the certificate")
	}
}

func TestFailedVerificationCanRetry(t *testing.T) {
	em := newEmitter(t.Context(), publishErrorBus{}, nil, "tenant", "run")
	em.prepared = map[string]bool{"items": true}
	em.confirmPrepared("items")
	if !em.prepared["items"] {
		t.Fatal("lost verification after publication failure")
	}
	bus := inproc.New()
	defer func() { _ = bus.Close() }()
	em.bus = bus
	em.confirmPrepared("items")
	if em.prepared["items"] {
		t.Fatal("successful retry still pending")
	}
}

func TestOnlyUnpreparedQuarantinesWaitForReview(t *testing.T) {
	err := &schema.PendingError{BlockError: &schema.BlockError{Resource: "items"}}
	q := map[string]pipeline.Quarantine{"waiting": {Err: err, Unprepared: true}, "written": {Err: err, Applied: true}}
	failed, pending := splitQuarantine(q)
	if len(failed) != 1 || failed[0] != "written" || len(pending) != 1 || pending[0] != "waiting" {
		t.Fatal(failed, pending)
	}
}
