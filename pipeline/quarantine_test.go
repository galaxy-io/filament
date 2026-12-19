package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/events"
)

type rowRejectingSink struct {
	fakeSink
	rejected  []filament.QuarantineEntry
	err       error
	validated string
	invalid   bool
}

func (s *rowRejectingSink) ValidateRows(_ context.Context, destination string, b *arrowbatch.Batch, _ filament.WritePolicy) ([]filament.RowRejection, error) {
	s.validated = destination
	if s.invalid {
		return []filament.RowRejection{{Index: b.NumRows(), Reason: "invalid_value"}}, nil
	}
	var bad []filament.RowRejection
	for i := range b.NumRows() {
		if b.Rows().Column(0).(*array.Int64).Value(i) < 0 {
			bad = append(bad, filament.RowRejection{Index: i, Column: "id", Reason: "invalid_value", Message: "negative id"})
		}
	}
	return bad, nil
}

func (s *rowRejectingSink) WriteQuarantine(_ context.Context, entries []filament.QuarantineEntry) error {
	if s.err != nil {
		return s.err
	}
	s.rejected = append(s.rejected, entries...)
	return nil
}

func runRowQuarantine(t *testing.T, sink filament.Sink, limit, batchRows int, ids ...int64) (*Pipeline, []events.Fact, error) {
	t.Helper()
	var rows []row
	for _, id := range ids {
		rows = append(rows, row{resource: "source", id: id, meta: filament.RowMeta{Coarse: true}})
	}
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.DestinationResource = "target"
	facts := &collector{}
	p := New(Config{
		Tenant: "t1", Run: "r1", Sink: sink, Emit: facts.emit,
		WritePolicies: map[string]filament.WritePolicy{"source": policy},
		Options:       filament.RunOptions{BatchMaxRows: batchRows}, FlushInterval: time.Hour,
		RowQuarantineLimit: limit,
	})
	p.Start(context.Background())
	p.CloseIngest(push(p.Records(), rows))
	err := p.Wait()
	return p, facts.events(), err
}

func TestRowQuarantineKeepsOriginalProgress(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ids     []int64
		written int64
	}{
		{"mixed", []int64{1, -3, 2}, 2},
		{"all rejected", []int64{-3}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := &rowRejectingSink{fakeSink: fakeSink{encodedIntegrity: true}}
			p, facts, err := runRowQuarantine(t, sink, 1, 3, tc.ids...)
			if err != nil {
				t.Fatal(err)
			}
			if sink.validated != "target" || len(sink.rejected) != 1 || len(p.RowQuarantine()) != 1 {
				t.Fatalf("unexpected rejection: %+v, validated %q", sink.rejected, sink.validated)
			}
			entry := sink.rejected[0]
			var payload map[string]any
			if json.Unmarshal([]byte(entry.RowJSON), &payload) != nil || entry.RunID != "r1" || entry.Resource != "source" || payload["id"] != float64(-3) {
				t.Fatalf("unexpected quarantine entry: %+v", entry)
			}
			var written int64
			var acked, verified int
			for _, f := range facts {
				switch d := f.Data.(type) {
				case events.BatchWrittenEvent:
					written += d.Records
					_, ack, _, _, ok := checkpoint.CoarseDelta(d.Checkpoint)
					if ok {
						acked += ack
					}
				case events.EncodedIntegrityVerifiedEvent:
					verified++
				}
			}
			if written != tc.written || acked != len(tc.ids) || (verified == 1) != (written > 0) {
				t.Fatalf("written=%d, acknowledged=%d, integrity checks=%d", written, acked, verified)
			}
			if got := int64(len(sink.batches())); (got == 1) != (written > 0) {
				t.Fatalf("Apply calls = %d for %d written rows", got, written)
			}
		})
	}
}

func TestRowQuarantineFailureStopsCheckpoint(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sink  *rowRejectingSink
		limit int
		want  string
	}{
		{"persistence", &rowRejectingSink{err: errors.New("destination unavailable")}, 2, "destination unavailable"},
		{"limit", new(rowRejectingSink), 1, "exceeded the quarantine limit"},
		{"validator contract", &rowRejectingSink{invalid: true}, 2, "invalid row rejections"},
		{"CRC", &rowRejectingSink{fakeSink: fakeSink{corrupt: true}}, 2, "CRC divergence"},
		{"Apply", &rowRejectingSink{fakeSink: fakeSink{failOn: 1}}, 2, "boom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, facts, err := runRowQuarantine(t, tc.sink, tc.limit, 3, -1, -2, 3)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("failure = %v", err)
			}
			for _, fact := range facts {
				if _, wrote := fact.Data.(events.BatchWrittenEvent); wrote {
					t.Fatalf("failed batch advanced progress: %+v", fact)
				}
			}
		})
	}
}

func TestRowQuarantineReplayIgnoresBatchBoundariesAndOrder(t *testing.T) {
	first, replay := new(rowRejectingSink), new(rowRejectingSink)
	_, _, err := runRowQuarantine(t, first, 2, 2, 1, -2, -2)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runRowQuarantine(t, replay, 2, 3, -2, -2, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.rejected) != 2 || len(replay.rejected) != 2 {
		t.Fatalf("expected two rejects in each read, got %d and %d", len(first.rejected), len(replay.rejected))
	}
	if first.rejected[0].ID == first.rejected[1].ID {
		t.Fatal("distinct identical source records share one ID")
	}
	for i, entry := range first.rejected {
		if entry.ID != replay.rejected[i].ID {
			t.Fatalf("replayed entry %d changed identity", i)
		}
	}
}
