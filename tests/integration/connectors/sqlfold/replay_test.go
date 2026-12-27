//go:build integration

package sqlfold_test

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	postgres "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

type collector struct{ testutil.CollectSink }

func (*collector) Control(context.Context, filament.Control) error { return nil }

// A committed delete can remove the predecessor of an earlier transaction
// when the worker dies before checkpointing. Reopen with a one-row boundary.
func TestToastReplayAfterDelete(t *testing.T) {
	pg := testcontainers.SharedPostgresCDC(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exec := func(q string, args ...any) { t.Helper(); _, err := pg.Pool().Exec(ctx, q, args...); must(err) }
	exec("CREATE TABLE events(id bigint PRIMARY KEY,note text NOT NULL,n bigint); ALTER TABLE events ALTER COLUMN note SET STORAGE EXTERNAL")
	note := strings.Repeat("external", 8192)
	exec("INSERT INTO events VALUES(1,$1,0),(2,$1,0)", note)
	src := pgsource.New()
	must(src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": pg.DSN(), "replication": "cdc", "snapshot_mode": "initial"})))
	defer src.Teardown(context.Background())
	schema, err := src.Schema(ctx, "events")
	must(err)
	policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	policy.Keys = schema.PrimaryKey
	dest := postgres.New()
	must(dest.Open(ctx, filament.RunSpec{Run: "replay", Sink: filament.Ref{Config: map[string]any{"dsn": pg.DSN(), "schema": "landing"}}, WritePolicies: map[string]filament.WritePolicy{"events": policy}}))
	defer dest.Close(ctx)
	must(dest.EnsureSchema(ctx, "events", schema))
	must(dest.Begin(ctx))
	opts := filament.StreamOpenOpts{Resources: []string{"events"}, PartialUpdates: map[string]bool{"events": true}, Retains: map[string]bool{"events": true}, CommittedPositions: filament.DomainPositions{}, Membership: map[string]filament.ReplicationStreamResourceStatus{"events": filament.ReplicationStreamResourceActive}, Attempt: filament.AttemptRef{RunID: "run", ExecutionID: "exec", StreamID: "toast-sql", Generation: 1}, CheckAuthority: func(context.Context) error { return nil }}
	open := func() filament.StreamSession {
		opts.Attempt.Token++
		session, err := src.OpenStream(ctx, opts)
		must(err)
		return session
	}
	session := open()
	var out collector
	read := func(certify bool, limit int) int {
		t.Helper()
		defer out.Release()
		var coverage filament.Coverage
		for len(coverage.Positions) == 0 {
			coverage, err = session.Read(ctx, &out, filament.Boundary{MaxRecords: limit, MaxWait: time.Second})
			must(err)
		}
		partial := 0
		for _, b := range out.BatchesFor("events") {
			if b.HasPartialUpdates() {
				partial++
			}
			_, err := dest.Apply(ctx, b, filament.ApplyOptions{Policy: policy})
			must(err)
		}
		if certify {
			maps.Copy(opts.CommittedPositions, coverage.Positions)
			must(session.Acknowledge(ctx, coverage))
		}
		return partial
	}
	read(true, 100)
	exec("UPDATE events SET n=1 WHERE id=1")
	exec("DELETE FROM events WHERE id=1")
	if n := read(false, 2); n != 1 {
		t.Fatalf("got %d live patches", n)
	}
	must(session.Close(ctx))
	session = open()
	defer session.Close(context.Background())
	if n := read(true, 1); n != 0 {
		t.Fatalf("replayed %d orphan patches", n)
	}
	exec("UPDATE events SET n=2 WHERE id=2")
	if n := read(true, 1); n != 1 {
		t.Fatalf("got %d live patches after replay", n)
	}
	must(dest.Commit(ctx))
	var count int
	must(pg.Pool().QueryRow(ctx, "SELECT count(*) FROM landing.events WHERE id=1 OR note IS DISTINCT FROM $1 OR n IS DISTINCT FROM 2", note).Scan(&count))
	if count != 0 {
		t.Fatal("unexpected merged row after replay")
	}
	var got string
	must(pg.Pool().QueryRow(ctx, "SELECT note FROM landing.events WHERE id=2").Scan(&got))
	if got != note {
		t.Fatal("lost inherited value")
	}
}
