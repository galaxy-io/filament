package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/rowmodel"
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

func (s *rowRejectingSink) WriteQuarantine(_ context.Context, entries []filament.QuarantineEntry) ([]bool, error) {
	if s.err != nil {
		return nil, s.err
	}
	s.rejected = append(s.rejected, entries...)
	return nil, nil
}

func runRowQuarantine(t *testing.T, sink filament.Sink, limit, batchRows int, ids ...int64) (*Pipeline, []events.Fact, error) {
	t.Helper()
	var rows []row
	for _, id := range ids {
		rows = append(rows, row{resource: "source", id: id, meta: filament.RowMeta{Coarse: true}})
	}
	return runPartitionedQuarantine(t, sink, limit, batchRows, [][]row{rows})
}

func runPartitionedQuarantine(t *testing.T, sink filament.Sink, limit, batchRows int, parts [][]row) (*Pipeline, []events.Fact, error) {
	t.Helper()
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
	extractErr := func() error {
		for part, rows := range parts {
			w, err := p.Records().Builder("source", part, schema)
			if err != nil {
				return err
			}
			for _, row := range rows {
				w.Int64(row.id)
				w.String("x")
				if err := w.EndRow(row.meta); err != nil {
					return err
				}
			}
		}
		return nil
	}()
	p.CloseIngest(extractErr)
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

type nulRejectingSink struct{ rowRejectingSink }

func (*nulRejectingSink) ValidateRows(_ context.Context, _ string, b *arrowbatch.Batch, _ filament.WritePolicy) ([]filament.RowRejection, error) {
	var bad []filament.RowRejection
	names := b.Rows().Column(1).(*array.String)
	for i := range names.Len() {
		if strings.ContainsRune(names.Value(i), 0) {
			bad = append(bad, filament.RowRejection{Index: i, Column: "name", Reason: "invalid_text"})
		}
	}
	return bad, nil
}

// Quarantine sees the rows conformance produced. It takes only the values
// conformance left alone, never one it altered or refused to alter.
func TestRowQuarantineChecksConformedRows(t *testing.T) {
	text := func(c conform.Text) conform.Profile {
		return conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{rowmodel.LogicalString: {c}}}
	}
	for _, tc := range []struct {
		name        string
		from        conform.Profile
		mode        conform.Mode
		key         string
		altered     int64
		quarantined int
		cause       string
	}{
		{name: "altered value is written", key: "id", altered: 1},
		{name: "value outside the declared source bounds", from: text(conform.Text{}), key: "id", quarantined: 1},
		{name: "key is never altered", key: "name", cause: conform.CauseKey},
		{name: "conformance disabled", mode: conform.Enforce, key: "id", cause: conform.CauseDisabled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := rowmodel.Schema{Resource: "source", PrimaryKey: []string{tc.key}, Fields: []rowmodel.Field{
				{Name: "id", Logical: rowmodel.LogicalInt64},
				{Name: "name", Logical: rowmodel.LogicalString},
			}}
			sink := &nulRejectingSink{}
			facts := &collector{}
			p := New(Config{
				Tenant: "t1", Run: "r1", Sink: sink, Emit: facts.emit,
				WritePolicies:      map[string]filament.WritePolicy{"source": filament.WritePolicyForIngestion(filament.IngestionFullAppend)},
				Options:            filament.RunOptions{BatchMaxRows: 2},
				FlushInterval:      time.Hour,
				RowQuarantineLimit: 1,
				Conformance:        &Conformance{From: tc.from, To: text(conform.Text{}), Mode: tc.mode},
			})
			p.Start(t.Context())
			w, err := p.Records().Builder("source", 0, model)
			if err != nil {
				t.Fatal(err)
			}
			for i, name := range []string{"a\x00b", "good"} {
				w.Int64(int64(i))
				w.String(name)
				if err := w.EndRow(filament.RowMeta{}); err != nil {
					break // the batch the last row completes may already have failed
				}
			}
			p.CloseIngest(nil)
			err = p.Wait()

			var written, altered int64
			for _, f := range facts.events() {
				switch d := f.Data.(type) {
				case events.BatchWrittenEvent:
					written += d.Records
				case events.BatchConformedEvent:
					for _, a := range d.Alterations {
						altered += a.Values
					}
				}
			}
			if len(sink.rejected) != tc.quarantined || altered != tc.altered {
				t.Fatalf("quarantined %d and altered %d values, want %d and %d", len(sink.rejected), altered, tc.quarantined, tc.altered)
			}
			if tc.cause != "" {
				var violation *conform.ViolationError
				if !errors.As(err, &violation) || violation.Cause != tc.cause || written != 0 {
					t.Fatalf("wrote %d rows with failure %v, want cause %q", written, err, tc.cause)
				}
				return
			}
			if err != nil || written != int64(2-tc.quarantined) {
				t.Fatalf("wrote %d rows: %v", written, err)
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

func TestRowQuarantineReplayIgnoresShardLayoutAndOrder(t *testing.T) {
	first, replay := new(rowRejectingSink), new(rowRejectingSink)
	_, _, err := runPartitionedQuarantine(t, first, 3, 2, [][]row{
		{{id: 1}, {id: -2}},
		{{id: -2}, {id: -3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runPartitionedQuarantine(t, replay, 3, 3, [][]row{
		{{id: -3}, {id: -2}, {id: -2}, {id: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := func(entries []filament.QuarantineEntry) []string {
		out := make([]string, 0, len(entries))
		for _, entry := range entries {
			out = append(out, entry.ID)
		}
		slices.Sort(out)
		return out
	}
	firstIDs, replayIDs := ids(first.rejected), ids(replay.rejected)
	if len(firstIDs) != 3 || len(slices.Compact(slices.Clone(firstIDs))) != 3 || !slices.Equal(firstIDs, replayIDs) {
		t.Fatalf("quarantine IDs changed across replay or collapsed duplicates: %v -> %v", firstIDs, replayIDs)
	}
}

func TestKeylessQuarantineUsesResumableSourceIntervals(t *testing.T) {
	run := func(start []string, advance bool) []filament.QuarantineEntry {
		t.Helper()
		sink := new(rowRejectingSink)
		cp := checkpoint.KeysetCheckpoint{Shards: []checkpoint.KeysetShard{{Key: start}}}
		p := New(Config{
			Run: "run", Sink: sink, RowQuarantineLimit: 2,
			WritePolicies:     map[string]filament.WritePolicy{"source": filament.WritePolicyForIngestion(filament.IngestionFullAppend)},
			SourceCheckpoints: map[string]filament.Checkpoint{"source": cp.ToCheckpoint("source")},
		})
		p.Start(t.Context())
		w, err := p.Records().Builder("source", 0, schema)
		if err != nil {
			t.Fatal(err)
		}
		writeRejected := func() {
			t.Helper()
			w.Int64(-1)
			w.String("value")
			if err := w.EndRow(filament.RowMeta{}); err != nil {
				t.Fatal(err)
			}
		}
		writeRejected()
		if advance {
			if err := w.Drain(filament.RowMeta{Key: []string{"next-page"}}); err != nil {
				t.Fatal(err)
			}
			writeRejected()
		}
		p.CloseIngest(nil)
		if err := p.Wait(); err != nil {
			t.Fatal(err)
		}
		return sink.rejected
	}
	first := run(nil, true)
	replay := run(nil, false)
	resumed := run([]string{"next-page"}, false)
	if len(first) != 2 || len(replay) != 1 || len(resumed) != 1 {
		t.Fatalf("unexpected rejections: first=%d replay=%d resumed=%d", len(first), len(replay), len(resumed))
	}
	if first[0].ID == first[1].ID || first[0].ID != replay[0].ID || first[1].ID != resumed[0].ID {
		t.Fatal("source intervals must distinguish identical rows and preserve IDs across retries")
	}
}

func TestRowQuarantinePreservesIdenticalRowsWithSharedWatermark(t *testing.T) {
	duplicate := row{id: -1, meta: filament.RowMeta{Key: []string{"watermark"}}}
	first, replay := new(rowRejectingSink), new(rowRejectingSink)
	_, _, err := runPartitionedQuarantine(t, first, 2, 2, [][]row{{duplicate, duplicate}})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = runPartitionedQuarantine(t, replay, 2, 1, [][]row{{duplicate}, {duplicate}})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.rejected) != 2 || len(replay.rejected) != 2 || first.rejected[0].ID == first.rejected[1].ID {
		t.Fatalf("shared watermark lost occurrences: %v and %v", first.rejected, replay.rejected)
	}
	ids := func(entries []filament.QuarantineEntry) []string {
		out := []string{entries[0].ID, entries[1].ID}
		slices.Sort(out)
		return out
	}
	if !slices.Equal(ids(first.rejected), ids(replay.rejected)) {
		t.Fatal("replaying the same watermark across shards changed the IDs")
	}
}
