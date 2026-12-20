package runner

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/events"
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

func (s *quarantineTestSink) WriteQuarantine(_ context.Context, rows []filament.QuarantineEntry) error {
	s.rejected = append(s.rejected, rows...)
	return nil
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
