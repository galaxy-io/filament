//go:build integration

package iceberg

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

// A planned window loses key 1 to the binlog before the row has landed.
// The repair snapshot sees the second transaction, so a one-row cut must
// include both. Reopen before landing to exercise changed-key replay.
func TestMySQLImagesDuringCopy(t *testing.T) {
	for _, image := range []string{"MINIMAL", "NOBLOB"} {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			db := testcontainers.SharedMySQL(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			conn, err := db.DB.Conn(ctx)
			must(err)
			defer conn.Close()
			exec := func(q string) { t.Helper(); _, err := conn.ExecContext(ctx, q); must(err) }
			exec("SET SESSION binlog_row_image=" + image)
			defer exec("SET SESSION binlog_row_image=FULL")
			exec("CREATE TABLE events(id bigint PRIMARY KEY,note text,n int NOT NULL,tag enum('a','b'),payload blob)")
			exec("INSERT INTO events VALUES(1,'old',0,'b','keep'),(2,'other',0,'a','other')")
			src := mysqlsource.New()
			must(src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": "initial"})))
			defer src.Teardown(context.Background())
			w := newWarehouse(t)
			w.schema, err = src.Schema(ctx, "events")
			must(err)
			opts := filament.StreamOpenOpts{Resources: []string{"events"}, PartialUpdates: map[string]bool{"events": true}, CommittedPositions: filament.DomainPositions{}, Membership: map[string]filament.ReplicationStreamResourceStatus{"events": filament.ReplicationStreamResourceActive}, Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: "mysql-copy", Generation: 1}, CheckAuthority: func(context.Context) error { return nil }}
			done := false
			land := func() int {
				t.Helper()
				opts.Attempt.Token++
				session, err := src.OpenStream(ctx, opts)
				must(err)
				defer session.Close(context.Background())
				var coverage filament.Coverage
				probe := &toastProbe{}
				w.epoch(t, nil, func(p *pipeline.Pipeline) {
					probe.StreamRecordSink = p.Records().(filament.StreamRecordSink)
					for len(coverage.Positions) == 0 {
						coverage, err = session.Read(ctx, probe, filament.Boundary{MaxRecords: 1, MaxWait: 300 * time.Millisecond, MaxAge: time.Second})
						if err != nil {
							p.CloseIngest(err)
							t.Fatal(err)
						}
					}
				})
				maps.Copy(opts.CommittedPositions, coverage.Positions)
				must(session.Acknowledge(ctx, coverage))
				for _, pos := range coverage.Positions {
					if pos.Codec == mysqlsource.BaselineCodec {
						c, err := streamkit.ParseBaselineCursor(pos.Codec, pos)
						must(err)
						done = c.Done
					}
				}
				return probe.changes
			}
			land()
			exec("UPDATE events SET n=1 WHERE id=1")
			exec("UPDATE events SET note='new' WHERE id=1")
			if got := land(); got != 2 {
				t.Fatalf("reconciliation covered %d changes, want both transactions", got)
			}
			for !done {
				land()
			}
			_, records, err := w.table(t).Scan().ToArrowRecords(ctx)
			must(err)
			seen := map[string]int{}
			for rec, err := range records {
				must(err)
				for i := range int(rec.NumRows()) {
					id := rec.Column(0).ValueStr(i)
					seen[id]++
					if id == "1" && (rec.Column(1).ValueStr(i) != "new" || rec.Column(2).ValueStr(i) != "1" || rec.Column(3).ValueStr(i) != "b" || rec.Column(4).ValueStr(i) != "a2VlcA==") {
						t.Fatalf("incorrect recovered row %v", rec)
					}
				}
				rec.Release()
			}
			if seen["1"] != 1 || seen["2"] != 1 {
				t.Fatalf("wrong key ownership %v", seen)
			}
		})
	}
}
