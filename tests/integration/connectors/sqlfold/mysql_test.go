//go:build integration

package sqlfold_test

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	postgres "github.com/galaxy-io/filament/connectors/postgres/sink"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

func TestMySQLImageMerge(t *testing.T) {
	for _, image := range []string{"NOBLOB", "MINIMAL"} {
		t.Run(image, func(t *testing.T) {
			db := testcontainers.SharedMySQL(t)
			pg := testcontainers.SharedPostgres(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			_, err := db.RootDB.ExecContext(ctx, "SET GLOBAL binlog_row_image="+image)
			must(err)
			defer func() { _, err := db.RootDB.ExecContext(ctx, "SET GLOBAL binlog_row_image=FULL"); must(err) }()
			conn, err := db.DB.Conn(ctx)
			must(err)
			defer conn.Close()
			exec := func(q string) { t.Helper(); _, err := conn.ExecContext(ctx, q); must(err) }
			exec("SET SESSION binlog_row_image=" + image)
			defer exec("SET SESSION binlog_row_image=FULL")
			exec("CREATE TABLE events(tenant int,id bigint,n int,stamp smallint,note text,b blob,PRIMARY KEY(tenant,id))")
			exec("INSERT INTO events VALUES(1,1,0,42,'keep',X'00FF'),(1,2,0,43,'keep',X'00FF')")
			src := mysqlsource.New()
			must(src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "snapshot_mode": "initial", "max_conns": 1})))
			defer src.Teardown(context.Background())
			schema, err := src.Schema(ctx, "events")
			must(err)
			policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
			policy.Keys = schema.PrimaryKey
			dest := postgres.New()
			must(dest.Open(ctx, filament.RunSpec{Run: "image", Sink: filament.Ref{Config: map[string]any{"dsn": pg.DSN(), "schema": "landing"}}, WritePolicies: map[string]filament.WritePolicy{"events": policy}}))
			defer dest.Close(ctx)
			must(dest.EnsureSchema(ctx, "events", schema))
			must(dest.Begin(ctx))
			opts := filament.StreamOpenOpts{Resources: []string{"events"}, PartialUpdates: map[string]bool{"events": true}, Retains: map[string]bool{"events": true}, CommittedPositions: filament.DomainPositions{}, Membership: map[string]filament.ReplicationStreamResourceStatus{"events": filament.ReplicationStreamResourceActive}, Attempt: filament.AttemptRef{RunID: "image", ExecutionID: "exec", StreamID: "mysql-image", Generation: 1}, CheckAuthority: func(context.Context) error { return nil }}
			open := func() filament.StreamSession {
				t.Helper()
				opts.Attempt.Token++
				session, err := src.OpenStream(ctx, opts)
				must(err)
				return session
			}
			session := open()
			defer func() { _ = session.Close(context.Background()) }()
			var out collector
			read := func(certify bool, limit int) int {
				t.Helper()
				defer out.Release()
				var coverage filament.Coverage
				for len(coverage.Positions) == 0 {
					coverage, err = session.Read(ctx, &out, filament.Boundary{MaxRecords: limit, MaxWait: 300 * time.Millisecond, MaxAge: time.Second})
					must(err)
				}
				patches := 0
				for _, b := range out.BatchesFor("events") {
					if b.HasPartialUpdates() {
						patches++
						if b.IsUnchanged(0, 0) || b.IsUnchanged(0, 1) || !b.IsUnchanged(0, 5) || b.IsUnchanged(0, 3) != (image == "MINIMAL") {
							t.Fatal("wrong image mask")
						}
					}
					_, err := dest.Apply(ctx, b, filament.ApplyOptions{Policy: policy})
					must(err)
				}
				if certify {
					maps.Copy(opts.CommittedPositions, coverage.Positions)
					must(session.Acknowledge(ctx, coverage))
				}
				return patches
			}
			read(true, 100) // anchor
			read(true, 100) // merge window
			exec("UPDATE events SET n=1")
			if n := read(true, 2); n != 2 {
				t.Fatalf("got %d live patches", n)
			}
			exec("UPDATE events SET n=2 WHERE id=1")
			exec("DELETE FROM events WHERE id=1")
			if n := read(false, 2); n != 1 {
				t.Fatalf("got %d patches before delete", n)
			}
			must(session.Close(ctx))
			session = open()
			if n := read(true, 1); n != 0 {
				t.Fatalf("replayed %d orphan patches", n)
			}
			exec("UPDATE events SET note=NULL,n=3 WHERE id=2")
			if n := read(true, 1); n != 1 {
				t.Fatalf("got %d patches for explicit null", n)
			}
			must(dest.Commit(ctx))
			var count int
			must(pg.Pool().QueryRow(ctx, "SELECT count(*) FROM landing.events WHERE tenant=1 AND id=2 AND n=3 AND stamp=43 AND note IS NULL AND b=decode('00ff','hex')").Scan(&count))
			if count != 1 {
				t.Fatal("incorrect surviving row")
			}
			must(pg.Pool().QueryRow(ctx, "SELECT count(*) FROM landing.events").Scan(&count))
			if count != 1 {
				t.Fatal("replayed delete lost")
			}
		})
	}
}
