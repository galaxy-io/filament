package runner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

type quarantineTestSink struct {
	isoSink
	failCommit bool
	rejected   []filament.QuarantineEntry
}

func (*quarantineTestSink) ValidateRows(_ context.Context, _ string, batch *arrowbatch.Batch, _ filament.WritePolicy) ([]filament.RowRejection, error) {
	values := batch.Rows().Column(0).(*array.Int64)
	for i := range values.Len() {
		if values.Value(i) == 0 {
			return []filament.RowRejection{{Index: i, Column: "id", Reason: "invalid_value"}}, nil
		}
	}
	return nil, nil
}

func (s *quarantineTestSink) WriteQuarantine(_ context.Context, rows []filament.QuarantineEntry) ([]bool, error) {
	s.rejected = append(s.rejected, rows...)
	return nil, nil
}

func (s *quarantineTestSink) Commit(ctx context.Context) error {
	if s.failCommit {
		return errors.New("commit unavailable")
	}
	return s.isoSink.Commit(ctx)
}

func TestRunOneReportsQuarantineAfterCommit(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failCommit bool
	}{
		{name: "completed"},
		{name: "commit failed", failCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &quarantineTestSink{failCommit: tc.failCommit}
			result := runWithFailurePolicy(t, &isoSource{rows: 3}, sink,
				map[string]any{filament.QuarantineConfigField().Name: float64(1)}, false, "items")
			event := result.terminal(t)
			if len(sink.rejected) != 1 || sink.rows["items"] != 2 {
				t.Fatalf("quarantined %d, applied %d", len(sink.rejected), sink.rows["items"])
			}
			if tc.failCommit {
				if _, ok := event.Data.(events.RunFailedEvent); !ok {
					t.Fatalf("failed commit emitted %s", event.Name)
				}
				return
			}
			done, ok := event.Data.(events.RunCompletedEvent)
			if !ok || done.Records != 2 || len(done.Quarantined) != 1 || done.Quarantined[0].Records != 1 {
				t.Fatalf("unexpected terminal event: %+v", event)
			}
		})
	}
}

func TestRunOneReportsRestoredQuarantineWithoutRecounting(t *testing.T) {
	for _, tc := range []struct {
		name            string
		rows            int
		failedResources []string
	}{
		{name: "no new rejections"},
		{name: "new rejection", rows: 3},
		{name: "isolated resource", rows: 3, failedResources: []string{"bad"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := sqlite.NewMemory()
			prior := filament.RowQuarantineSummary{Resource: "items", Reason: "invalid_value", Records: 2}
			state := filament.RunState{
				Run: "iso", Tenant: "t1", Status: filament.RunRequested, Quarantined: []filament.RowQuarantineSummary{prior},
			}
			if err := store.SaveRun(context.Background(), state); err != nil {
				t.Fatal(err)
			}
			sink := &quarantineTestSink{}
			resources := append([]string{"items"}, tc.failedResources...)
			outcome := runFromStoredState(t, store, &isoSource{rows: tc.rows, failBad: true}, sink,
				map[string]any{filament.QuarantineConfigField().Name: 1}, true, resources...)
			done, ok := outcome.terminal(t).Data.(events.RunCompletedEvent)
			if !ok || !slices.Equal(done.FailedResources, tc.failedResources) {
				t.Fatalf("unexpected terminal event: %+v", outcome.terminal(t))
			}
			want := prior
			delta := []events.RowQuarantineSummary(nil)
			if tc.rows > 0 {
				want.Records++
				delta = []events.RowQuarantineSummary{{Resource: prior.Resource, Reason: prior.Reason, Records: 1}}
			}
			if !slices.Equal(done.Quarantined, []events.RowQuarantineSummary{want}) || !slices.Equal(done.QuarantineDelta, delta) {
				t.Fatalf("quarantined = %+v, delta = %+v", done.Quarantined, done.QuarantineDelta)
			}
		})
	}
}

type quarantineSummaryFunc func(context.Context, filament.RunID) ([]filament.RowQuarantineSummary, error)

func (f quarantineSummaryFunc) SummarizeQuarantine(ctx context.Context, run filament.RunID) ([]filament.RowQuarantineSummary, error) {
	return f(ctx, run)
}

func TestResumablePartialReportsDurableQuarantineWithoutRecountingReplay(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bus := inproc.New()
	defer bus.Close()
	sub, err := bus.Subscribe(events.RunPattern("tenant", "run"), eventbus.SubOpts{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	totals := []events.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 3}}
	e := newEmitter(ctx, bus, nil, "tenant", "run")
	e.committedQuarantine = []events.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 2}}
	e.rowQuarantine = []events.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 1}}
	e.quarantineSummary = quarantineSummaryFunc(func(_ context.Context, run filament.RunID) ([]filament.RowQuarantineSummary, error) {
		if run != "run" {
			t.Fatalf("unexpected quarantine run ID: %q", run)
		}
		return totals, nil
	})
	e.failed(errors.New("read failed"), nil, true)
	var partial events.RunPartialEvent
	select {
	case msg := <-sub.C():
		fact, err := events.Decode(msg)
		if err != nil {
			t.Fatal(err)
		}
		var ok bool
		partial, ok = fact.Data.(events.RunPartialEvent)
		if !ok {
			t.Fatalf("expected partial run, got %s", fact.Name)
		}
	case <-ctx.Done():
		t.Fatal("missing partial run event")
	}
	if partial.Error != "read failed" || !slices.Equal(partial.Quarantined, totals) ||
		len(partial.QuarantineDelta) != 1 || partial.QuarantineDelta[0].Records != 1 {
		t.Fatalf("wrong partial quarantine: %+v", partial)
	}
	resumed := newEmitter(ctx, bus, nil, "tenant", "run")
	defer resumed.finish()()
	resumed.quarantineSummary = e.quarantineSummary
	resumed.seedProgress(filament.RunState{Quarantined: partial.Quarantined})
	resumed.reconcileQuarantine(ctx)
	total, delta := resumed.quarantineReport()
	if !slices.Equal(total, totals) || len(delta) != 0 {
		t.Fatalf("resume recounted stored rows: total=%v delta=%v", total, delta)
	}
}

type durableQuarantineTestSink struct {
	quarantineTestSink
	quarantineSummaryFunc
	replay bool
}

func (s *durableQuarantineTestSink) WriteQuarantine(_ context.Context, entries []filament.QuarantineEntry) ([]bool, error) {
	s.rejected = append(s.rejected, entries...)
	inserted := make([]bool, len(entries))
	for i := range inserted {
		inserted[i] = !s.replay
	}
	return inserted, nil
}

func TestRunOneReportsStoredQuarantineOnReplay(t *testing.T) {
	store := sqlite.NewMemory()
	totals := []filament.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 2}}
	if err := store.SaveRun(t.Context(), filament.RunState{
		Run: "iso", Tenant: "t1", Status: filament.RunRequested, Quarantined: totals,
	}); err != nil {
		t.Fatal(err)
	}
	sink := &durableQuarantineTestSink{replay: true}
	sink.quarantineSummaryFunc = func(_ context.Context, run filament.RunID) ([]filament.RowQuarantineSummary, error) {
		if run != "iso" {
			t.Fatalf("queried quarantine for run %q", run)
		}
		if len(sink.rejected) != 0 {
			return nil, errors.New("quarantine unavailable at completion")
		}
		return totals, nil
	}
	out := runFromStoredState(t, store, &isoSource{rows: 3}, sink,
		map[string]any{filament.QuarantineConfigField().Name: 1}, false, "items")
	done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
	if !ok || len(sink.rejected) != 1 || !slices.Equal(done.Quarantined, totals) || len(done.QuarantineDelta) != 0 {
		t.Fatalf("the replayed row inflated the terminal count: %+v", out.terminal(t))
	}
}

type heldQuarantineTestSink struct{ durableQuarantineTestSink }

func (*heldQuarantineTestSink) EnsureSchema(_ context.Context, resource string, _ rowmodel.Schema) error {
	return &schema.PendingError{BlockError: &schema.BlockError{Resource: resource}}
}

// A run whose every resource waits for schema review completes before the
// final quarantine read, so it reports what the opening read found.
func TestRunOneReportsStoredQuarantineWhenEveryResourceIsHeld(t *testing.T) {
	stored := []filament.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 2}}
	for _, tc := range []struct {
		name                 string
		saved, stored, delta []filament.RowQuarantineSummary
	}{
		{name: "already reported", saved: stored, stored: stored},
		{name: "not yet reported", stored: stored, delta: stored},
		{name: "authoritative empty", saved: stored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := sqlite.NewMemory()
			if err := store.SaveRun(t.Context(), filament.RunState{
				Run: "iso", Tenant: "t1", Status: filament.RunRequested, Quarantined: tc.saved,
			}); err != nil {
				t.Fatal(err)
			}
			sink := &heldQuarantineTestSink{}
			sink.quarantineSummaryFunc = func(context.Context, filament.RunID) ([]filament.RowQuarantineSummary, error) {
				return tc.stored, nil
			}
			out := runFromStoredState(t, store, &conformSource{}, sink,
				map[string]any{filament.QuarantineConfigField().Name: 1}, true, "items")
			done, ok := out.terminal(t).Data.(events.RunCompletedEvent)
			if !ok || !slices.Equal(done.PendingResources, []string{"items"}) || sink.commits != 0 {
				t.Fatalf("unexpected terminal event after %d commits: %+v", sink.commits, out.terminal(t))
			}
			if done.Quarantined == nil || !slices.Equal(done.Quarantined, tc.stored) || !slices.Equal(done.QuarantineDelta, tc.delta) {
				t.Fatalf("quarantined = %#v, delta = %#v", done.Quarantined, done.QuarantineDelta)
			}
		})
	}
}

func TestRunOneReconcilesQuarantineBeforeCommit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		finalFailures int
		openingFails  bool
		empty         bool
		oldRowsPurged bool
	}{
		{name: "retry succeeds", finalFailures: 1},
		{name: "final read unavailable", finalFailures: 3},
		{name: "opening read unavailable", openingFails: true},
		{name: "authoritative empty", empty: true},
		{name: "new inserts after cleanup", oldRowsPurged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := sqlite.NewMemory()
			totals := []filament.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 1}}
			var prior []filament.RowQuarantineSummary
			rows := 3
			if tc.empty {
				prior, totals, rows = totals, nil, 0
			} else if tc.oldRowsPurged {
				prior = []filament.RowQuarantineSummary{{Resource: "items", Reason: "invalid_value", Records: 2}}
			}
			if err := store.SaveRun(t.Context(), filament.RunState{
				Run: "iso", Tenant: "t1", Status: filament.RunRequested, Quarantined: prior,
			}); err != nil {
				t.Fatal(err)
			}
			sink := &durableQuarantineTestSink{}
			reads := 0
			sink.quarantineSummaryFunc = func(_ context.Context, _ filament.RunID) ([]filament.RowQuarantineSummary, error) {
				if sink.commits != 0 {
					t.Fatal("quarantine totals were read after commit")
				}
				reads++
				if tc.openingFails {
					return nil, errors.New("quarantine unavailable at open")
				}
				if reads == 1 {
					if tc.oldRowsPurged {
						return nil, nil
					}
					return prior, nil
				}
				if reads <= tc.finalFailures+1 {
					return nil, errors.New("quarantine unavailable")
				}
				return totals, nil
			}
			out := runFromStoredState(t, store, &isoSource{rows: rows}, sink,
				map[string]any{filament.QuarantineConfigField().Name: 1}, false, "items")
			terminal := out.terminal(t)
			if tc.openingFails {
				failed, ok := terminal.Data.(events.RunFailedEvent)
				if !ok || !strings.Contains(failed.Error, "load row quarantine") || len(sink.rows) != 0 || sink.commits != 0 || reads != 3 {
					t.Fatalf("unavailable opening totals produced %v after %d reads", terminal.Data, reads)
				}
				return
			}
			done, ok := terminal.Data.(events.RunCompletedEvent)
			wantReads := min(tc.finalFailures+2, 4)
			if !ok || done.Quarantined == nil || !slices.Equal(done.Quarantined, totals) ||
				!slices.Equal(done.QuarantineDelta, totals) || sink.commits != 1 || sink.sinkAborts != 0 || reads != wantReads {
				t.Fatalf("terminal=%+v after %d reads, %d commits, and %d aborts", terminal.Data, reads, sink.commits, sink.sinkAborts)
			}
		})
	}
}
