package server

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
)

// A completion that reaches a run already stored failed, as a reaped run's own
// completion does, is answered by what the tracker decides: the completion
// when it is accepted, the stored failure when it is refused.
func TestTailLateOutcome(t *testing.T) {
	for _, tt := range []struct {
		name    string
		refused bool
		want    string
	}{
		{name: "accepted", want: events.RunCompleted.Name()},
		{name: "refused", refused: true, want: events.RunFailed.Name()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			store := sqlite.NewMemory()
			reaped := filament.RunState{Run: "run-a", Tenant: "tenant", Status: filament.RunFailed, Error: "reaped"}
			if err := store.SaveRun(ctx, reaped); err != nil {
				t.Fatal(err)
			}
			bus := inproc.New()
			sub, err := bus.Subscribe(events.RunPattern("tenant", "run-a"), eventbus.SubOpts{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sub.Close() }()
			envelope := events.Envelope{Tenant: "tenant", Run: "run-a", At: time.Now()}
			completion := events.NewFact(events.RunCompleted, envelope, events.RunCompletedEvent{})

			// What the tracker does with the completion.
			folded := make(chan error, 1)
			go func() {
				time.Sleep(50 * time.Millisecond)
				if !tt.refused {
					state := reaped
					state.Status = filament.RunCompleted
					folded <- store.SaveRun(ctx, state)
					return
				}
				state := reaped
				state.Error = "replication stream retired"
				if err := store.SaveRun(ctx, state); err != nil {
					folded <- err
					return
				}
				folded <- events.Emit(ctx, bus, events.RunOutcomeRefused, envelope,
					events.RunOutcomeRefusedEvent{Outcome: completion.Name, Error: state.Error})
			}()

			var sent []*ingestionv1.TailRunResponse
			send := func(r *ingestionv1.TailRunResponse) error { sent = append(sent, r); return nil }
			api := New(nil, store, nil, bus)
			if err := api.tailLateOutcome(ctx, "tenant", "run-a", completion, filament.RunCompleted, sub, send); err != nil {
				t.Fatal(err)
			}
			if err := <-folded; err != nil {
				t.Fatal(err)
			}
			if len(sent) != 1 || sent[0].GetEvent().GetEventType() != tt.want {
				t.Fatalf("sent %v, want one %s", sent, tt.want)
			}
		})
	}
}
