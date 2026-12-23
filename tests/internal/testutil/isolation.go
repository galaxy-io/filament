//go:build integration

package testutil

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/runner"
)

// RunToTerminal replays one bounded run's facts after RunOne returns.
func RunToTerminal(t testing.TB, ctx context.Context, sources *registry.Sources, sinks *registry.Sinks, spec filament.RunSpec) events.Fact {
	t.Helper()
	bus := inproc.New()
	defer func() { _ = bus.Close() }()
	store := sqlite.NewMemory()
	defer func() { _ = store.Close() }()
	// Run-scoped checkpoint seeds reference the run created by the dispatcher.
	if err := store.CreateRun(ctx, filament.RunState{Tenant: spec.Tenant, Run: spec.Run, Status: filament.RunRunning}); err != nil {
		t.Fatalf("create run: %v", err)
	}
	if err := runner.RunOne(ctx, runner.Deps{Bus: bus, DataStore: store, Sources: sources, Sinks: sinks}, spec); err != nil {
		t.Fatalf("RunOne: %v", err)
	}
	sub, err := bus.Subscribe(events.RunPattern(spec.Tenant, spec.Run), eventbus.SubOpts{FromSeq: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case msg, ok := <-sub.C():
			if !ok {
				t.Fatal("subscription closed before terminal event")
			}
			fact, err := events.Decode(msg)
			if err != nil {
				t.Fatal(err)
			}
			if err := msg.Ack(); err != nil {
				t.Fatal(err)
			}
			switch fact.Data.(type) {
			case events.RunCompletedEvent, events.RunFailedEvent, events.RunPartialEvent, events.RunCanceledEvent:
				return fact
			}
		case <-timeout:
			t.Fatal("missing terminal event")
		}
	}
}

// IsolationSink counts emitted rows without retaining batches. Inspect its maps after extraction.
type IsolationSink struct {
	builders []*arrowbatch.Builder
	mu       sync.Mutex
	Rows     map[string]int
	Failed   map[string]error
}

func (s *IsolationSink) FailResource(resource string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Failed == nil {
		s.Failed = make(map[string]error)
	}
	s.Failed[resource] = err
}

func (s *IsolationSink) Builder(resource string, _ int, schema filament.RecordSchema) (filament.RowWriter, error) {
	b := arrowbatch.NewBuilder(arrowbatch.Schema(schema), nil, arrowbatch.Options{MaxRows: 50}, &rowCounter{s, resource})
	s.mu.Lock()
	s.builders = append(s.builders, b)
	s.mu.Unlock()
	return b, nil
}

// Finish flushes the last partial batch of each shard, as the pipeline does after extraction.
func (s *IsolationSink) Finish(t testing.TB) {
	t.Helper()
	for _, b := range s.builders {
		if err := b.Flush(); err != nil {
			t.Errorf("flush shard: %v", err)
		}
		if err := b.Close(); err != nil {
			t.Errorf("close shard: %v", err)
		}
	}
	s.builders = nil
}

type rowCounter struct {
	sink     *IsolationSink
	resource string
}

func (c *rowCounter) Chunk(batch *arrowbatch.Batch) error {
	defer batch.Release()
	s := c.sink
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Rows == nil {
		s.Rows = make(map[string]int)
	}
	s.Rows[c.resource] += int(batch.Rows().NumRows())
	return nil
}
func (*rowCounter) Drained(filament.RowMeta, int) error { return nil }
