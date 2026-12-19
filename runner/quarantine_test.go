package runner

import (
	"context"
	"errors"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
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
