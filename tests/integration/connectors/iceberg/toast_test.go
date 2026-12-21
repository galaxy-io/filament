//go:build integration

package iceberg

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"

	"github.com/galaxy-io/filament"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

type toastProbe struct {
	filament.StreamRecordSink
	inherited int
	writer    *toastProbeWriter
	changes   int
}

type toastProbeWriter struct {
	filament.RowWriter
	probe *toastProbe
}

func (p *toastProbe) Builder(resource string, part int, schema filament.RecordSchema) (filament.RowWriter, error) {
	writer, err := p.StreamRecordSink.Builder(resource, part, schema)
	if err != nil {
		return nil, err
	}
	p.writer = &toastProbeWriter{writer, p}
	return p.writer, nil
}

func (w *toastProbeWriter) EndRow(meta filament.RowMeta) error {
	if meta.LSN != "" {
		w.probe.changes++
	}
	if len(meta.Unchanged) == 1 && meta.Unchanged[0] == 1 {
		w.probe.inherited++
	}
	return w.RowWriter.EndRow(meta)
}

// Land a real pgoutput unchanged field, then lose the checkpoint. Replaying
// the transaction must preserve the payload without a second table commit.
func TestPostgresToastMerge(t *testing.T) {
	for _, mode := range []string{"merge-on-read", "copy-on-write"} {
		t.Run(mode, func(t *testing.T) {
			pg := testcontainers.SharedPostgresCDC(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pg.Pool().Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("CREATE TABLE events (id bigint primary key, note text, status text); ALTER TABLE events ALTER COLUMN note SET STORAGE EXTERNAL")
			note := strings.Repeat("external value", 8192)
			exec("INSERT INTO events VALUES (1,$1,'pending')", note)
			src := pgsource.New()
			if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "replication": "cdc", "snapshot_mode": "initial"})); err != nil {
				t.Fatal(err)
			}
			defer src.Teardown(context.Background())
			w := newWarehouse(t)
			w.mode = mode
			var err error
			w.schema, err = src.Schema(ctx, "events")
			if err != nil {
				t.Fatal(err)
			}
			opts := filament.StreamOpenOpts{Resources: []string{"events"}, PartialUpdates: map[string]bool{"events": true}, CommittedPositions: filament.DomainPositions{}, Membership: map[string]filament.ReplicationStreamResourceStatus{"events": filament.ReplicationStreamResourceActive}, Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: "toast-test", Generation: 1}, CheckAuthority: func(context.Context) error { return nil }}
			land := func(certify bool, wantInherited int) {
				t.Helper()
				opts.Attempt.Token++
				session, err := src.OpenStream(ctx, opts)
				if err != nil {
					t.Fatal(err)
				}
				defer session.Close(context.Background())
				var coverage filament.Coverage
				probe := &toastProbe{}
				w.epoch(t, nil, func(p *pipeline.Pipeline) {
					probe.StreamRecordSink = p.Records().(filament.StreamRecordSink)
					for len(coverage.Positions) == 0 {
						coverage, err = session.Read(ctx, probe, filament.Boundary{MaxRecords: 1, MaxWait: time.Second})
						if err != nil {
							p.CloseIngest(err)
							t.Fatal(err)
						}
					}
				})
				if probe.inherited != wantInherited {
					t.Fatalf("inherited %d notes, want %d", probe.inherited, wantInherited)
				}
				if certify {
					maps.Copy(opts.CommittedPositions, coverage.Positions)
					if err := session.Acknowledge(ctx, coverage); err != nil {
						t.Fatal(err)
					}
				}
			}
			land(true, 0)
			exec("UPDATE events SET status='done' WHERE id=1")
			land(false, 1)
			before := w.table(t).CurrentSnapshot().SnapshotID
			land(true, 1)
			tbl := w.table(t)
			if before != tbl.CurrentSnapshot().SnapshotID {
				t.Fatal("replay wrote another snapshot")
			}
			_, records, err := tbl.Scan().ToArrowRecords(ctx)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for rec, err := range records {
				if err != nil {
					t.Fatal(err)
				}
				for i := range int(rec.NumRows()) {
					count++
					if rec.Column(1).(*array.String).Value(i) != note || rec.Column(2).ValueStr(i) != "done" {
						t.Fatal("incorrect merged row")
					}
				}
				rec.Release()
			}
			if count != 1 {
				t.Fatalf("got %d rows", count)
			}
		})
	}
}

// Change rows in the last block before their window. Exercise both orders:
// WAL first, and a completed copy followed by a restart with old WAL.
func TestToastDuringCopy(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		logFirst bool
	}{{"merge-on-read", true}, {"copy-on-write", false}} {
		t.Run(tc.mode, func(t *testing.T) {
			pg := testcontainers.SharedPostgresCDC(t)
			ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
			defer cancel()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			exec := func(sql string, args ...any) { t.Helper(); _, err := pg.Pool().Exec(ctx, sql, args...); must(err) }
			exec("CREATE TABLE events (id bigint primary key, note text, status text); ALTER TABLE events ALTER COLUMN note SET STORAGE EXTERNAL; ALTER TABLE events ALTER COLUMN status SET STORAGE PLAIN")
			note := strings.Repeat("payload", 4096)
			exec("INSERT INTO events SELECT i, $1, repeat('s', 1200) FROM generate_series(1,30) i", note)
			src := pgsource.New()
			must(src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "replication": "cdc", "snapshot_mode": "initial", "shard_pages": 1, "max_conns": 1})))
			defer src.Teardown(context.Background())
			w := newWarehouse(t)
			w.mode = tc.mode
			var err error
			w.schema, err = src.Schema(ctx, "events")
			must(err)
			opts := filament.StreamOpenOpts{
				Resources: []string{"events"}, PartialUpdates: map[string]bool{"events": true}, CommittedPositions: filament.DomainPositions{},
				Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: "toast-copy", Generation: 1},
				CheckAuthority: func(context.Context) error { return nil },
			}
			var session filament.StreamSession
			var probe *toastProbe
			open := func() {
				if session != nil {
					must(session.Close(ctx))
				}
				opts.Attempt.Token++
				session, err = src.OpenStream(ctx, opts)
				must(err)
				probe = &toastProbe{}
			}
			open()
			defer func() { _ = session.Close(context.Background()) }()
			done := false
			step := func(age time.Duration, certify bool) {
				t.Helper()
				var coverage filament.Coverage
				w.epoch(t, nil, func(p *pipeline.Pipeline) {
					probe.StreamRecordSink = p.Records().(filament.StreamRecordSink)
					// The source keeps one writer while the fixture opens a fresh
					// pipeline for every destination commit.
					if probe.writer != nil {
						probe.writer.RowWriter, err = probe.StreamRecordSink.Builder("events", 0, w.schema)
						must(err)
					}
					for len(coverage.Positions) == 0 {
						coverage, err = session.Read(ctx, probe, filament.Boundary{MaxRecords: 1, MaxAge: age, MaxWait: time.Second})
						if err != nil {
							p.CloseIngest(err)
							t.Fatal(err)
						}
					}
				})
				if !certify {
					return
				}
				for _, pos := range coverage.Positions {
					if pos.Codec == pgsource.BaselineCodec {
						c, err := streamkit.ParseBaselineCursor(pos.Codec, pos)
						must(err)
						done = c.Done
					}
				}
				maps.Copy(opts.CommittedPositions, coverage.Positions)
				must(session.Acknowledge(ctx, coverage))
			}
			step(time.Minute, true)
			if done {
				t.Fatal("expected multiple windows")
			}
			exec("UPDATE events SET status='changed' WHERE id>=28")
			exec("UPDATE events SET note=$1 WHERE id=29", note+"-new")
			exec("UPDATE events SET status='final' WHERE id=29")
			exec("DELETE FROM events WHERE id=30")
			if tc.logFirst {
				step(0, false)
				if probe.changes != 6 {
					t.Fatalf("cut WAL after %d of 6 changes", probe.changes)
				}
				open() // the table committed, but the WAL checkpoint did not
			}
			for !done {
				step(time.Minute, true)
			}
			open() // the copy is certified but all six changes are still in WAL
			// One read boundary is intentional. Repair must hold the cut through
			// the delete of key 30 even with MaxRecords set to one. Draining
			// multiple epochs here would hide a premature checkpoint.
			step(time.Second, true)
			if probe.changes != 6 {
				t.Fatalf("replayed %d of 6 changes", probe.changes)
			}
			tbl := w.table(t)
			_, records, err := tbl.Scan().ToArrowRecords(ctx)
			must(err)
			seen := map[int64]bool{}
			for rec, err := range records {
				must(err)
				for i := range int(rec.NumRows()) {
					id := rec.Column(0).(*array.Int64).Value(i)
					if id < 1 || id >= 30 || seen[id] {
						t.Fatalf("unexpected key %d", id)
					}
					seen[id] = true
					wantNote, status := note, strings.Repeat("s", 1200)
					if id == 28 {
						status = "changed"
					}
					if id == 29 {
						status = "final"
						wantNote += "-new"
					}
					if rec.Column(1).ValueStr(i) != wantNote || rec.Column(2).ValueStr(i) != status {
						t.Fatalf("wrong contents for key %d", id)
					}
				}
				rec.Release()
			}
			if len(seen) != 29 {
				t.Fatalf("got %d rows", len(seen))
			}
		})
	}
}
