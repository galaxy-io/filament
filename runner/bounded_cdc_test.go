package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
)

type drainStore struct {
	*continuousTestStore
	filament.ReplicationStreamStore
}

func (*drainStore) LoadReplicationStream(context.Context, string) (filament.ReplicationStream, error) {
	return filament.ReplicationStream{ID: "stream", Generation: 1, Status: filament.ReplicationStreamActive}, nil
}

func (*drainStore) ListRetiredReplicationStreams(context.Context, string, string) ([]filament.ReplicationStream, error) {
	return nil, nil
}

func (*drainSource) BindReplicationStream(config map[string]any, _ filament.ReplicationStream) (map[string]any, error) {
	return config, nil
}

func (*drainStore) LoadRun(context.Context, filament.TenantID, filament.RunID) (filament.RunState, error) {
	return filament.RunState{}, filament.ErrNotFound
}

func (s *drainStore) ClaimBoundedAttempt(context.Context, filament.StreamStateRequest, filament.RunID, time.Duration) (filament.Attempt, error) {
	return *s.state.Attempt, nil
}

type drainSource struct {
	*orderedContinuousSource
	filament.ReplicationStreamPlanner
}

func (s *drainSource) OpenStream(context.Context, filament.StreamOpenOpts) (filament.StreamSession, error) {
	return s, nil
}
func (s *drainSource) DrainComplete(context.Context) (bool, error) { return s.ack == 1, nil }

func TestRunOneBoundedCDC(t *testing.T) {
	for _, fail := range []bool{false, true} {
		cfg, store, src, _ := continuousFixture(t)
		store.fail = fail
		src.keys = []string{"value"}
		source := &drainSource{orderedContinuousSource: &orderedContinuousSource{src}}
		sink := &orderedContinuousSink{}
		plan, err := filament.PlanContinuousWrite(source.Spec(), sink.Spec(), filament.WriteMerge)
		if err != nil {
			t.Fatal(err)
		}
		spec := cfg.Spec
		spec.Options = filament.RunOptions{Execution: filament.ExecutionBounded, DrainToHead: true}
		spec.Source.Connector = "log"
		spec.Sink.Connector = "dst"
		spec.ReplicationStream = &filament.StreamRef{ID: "stream", Generation: 1}
		spec.Resources = []string{"events", "other"}
		spec.WritePolicies = map[string]filament.WritePolicy{"": plan.Policy}
		spec.IngestionTypes = map[string]filament.IngestionType{"": filament.IngestionCDCMerge}
		store.state.Attempt.Spec = spec
		spec.StreamAttempt = nil
		sources := registry.NewSources()
		sources.Register("log", func() filament.Source { return source })
		sinks := registry.NewSinks()
		sinks.Register("dst", func() filament.Sink { return sink })
		bus := inproc.New()
		t.Cleanup(func() { _ = bus.Close() })
		facts, err := bus.Subscribe(events.AllPattern(), eventbus.SubOpts{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = facts.Close() })
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		err = RunOne(ctx, Deps{DataStore: &drainStore{continuousTestStore: store}, Sources: sources, Sinks: sinks, Bus: bus}, spec)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		starts, completed, failed := 0, 0, 0
		for completed+failed == 0 {
			var msg eventbus.Message
			select {
			case msg = <-facts.C():
			case <-time.After(time.Second):
				t.Fatal("missing terminal event")
			}
			fact, err := events.Decode(msg)
			if err != nil {
				t.Fatal(err)
			}
			_ = msg.Ack()
			switch d := fact.Data.(type) {
			case events.RunStartedEvent:
				starts++
			case events.RunCompletedEvent:
				completed++
			case events.RunFailedEvent:
				failed++
				if !fail || !strings.Contains(d.Error, "store unavailable") {
					t.Fatalf("unexpected failure: %s", d.Error)
				}
			case events.StreamAttemptEndedEvent:
				t.Fatal("continuous lifecycle leaked into bounded run")
			}
		}
		if starts != 1 || completed+failed != 1 || failed == 1 != fail || src.ack != completed || len(sink.ops) != 3 {
			t.Fatalf("fail=%v starts=%d completed=%d failed=%d ack=%d ops=%d", fail, starts, completed, failed, src.ack, len(sink.ops))
		}
	}
}
