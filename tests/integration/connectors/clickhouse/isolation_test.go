//go:build integration

// Package clickhouse_test runs bounded Postgres to ClickHouse runs that
// isolate resource failures, end to end through runner.RunOne.
package clickhouse_test

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	tcexec "github.com/testcontainers/testcontainers-go/exec"

	"github.com/galaxy-io/filament"
	chsink "github.com/galaxy-io/filament/connectors/clickhouse/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const chDest = "iso_ch"

// seedClickHouse creates four 500-row Postgres tables and the ClickHouse
// destinations two of them collide with.
//
//   - iso_ch_a replaces cleanly.
//   - iso_ch_b replaces, but a CHECK on its stage rejects IDs above 300.
//     Its destination holds 7 rows from before.
//   - iso_ch_c appends cleanly.
//   - iso_ch_d appends into a destination whose CHECK rejects every row.
func seedClickHouse(t *testing.T, ctx context.Context, pg *testcontainers.PG, server *testcontainers.CH) {
	t.Helper()
	_, err := pg.Pool().Exec(ctx, `
		DROP TABLE IF EXISTS iso_ch_a, iso_ch_b, iso_ch_c, iso_ch_d;
		CREATE TABLE iso_ch_a (id bigint PRIMARY KEY, v text);
		CREATE TABLE iso_ch_b (id bigint PRIMARY KEY, v text, n numeric);
		CREATE TABLE iso_ch_c (id bigint PRIMARY KEY, v text, n numeric);
		CREATE TABLE iso_ch_d (id bigint PRIMARY KEY, v text, n numeric);
		INSERT INTO iso_ch_a SELECT g, 'a' FROM generate_series(1, 500) g;
		INSERT INTO iso_ch_b SELECT g, 'b', g FROM generate_series(1, 500) g;
		INSERT INTO iso_ch_c SELECT g, 'c', g FROM generate_series(1, 500) g;
		INSERT INTO iso_ch_d SELECT g, 'd', g FROM generate_series(1, 500) g;`)
	if err != nil {
		t.Fatalf("seed postgres: %v", err)
	}
	for _, statement := range []string{
		"DROP DATABASE IF EXISTS " + chDest + " SYNC",
		"CREATE DATABASE " + chDest,
		"CREATE TABLE " + chDest + ".iso_ch_b (id Int64, v Nullable(String), n Nullable(Decimal(38, 9))) ENGINE = MergeTree ORDER BY tuple()",
		"INSERT INTO " + chDest + ".iso_ch_b SELECT number, 'old', number FROM numbers(7)",
		"CREATE TABLE " + chDest + ".iso_ch_d (id Int64, v Nullable(String), n Nullable(Decimal(38, 9)), CONSTRAINT not_d CHECK v != 'd') ENGINE = MergeTree ORDER BY tuple()",
	} {
		chQuery(t, ctx, server, statement)
	}
}

func chCount(t *testing.T, ctx context.Context, server *testcontainers.CH, query string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(chQuery(t, ctx, server, query), 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// chQuery runs one statement through clickhouse-client inside the container
// and returns its trimmed output.
func chQuery(t *testing.T, ctx context.Context, server *testcontainers.CH, query string) string {
	t.Helper()
	code, out, err := server.Container.Exec(ctx, []string{
		"clickhouse-client", "--user", server.Container.User, "--password", server.Container.Password, "--query", query,
	}, tcexec.Multiplexed())
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	text, _ := io.ReadAll(out)
	if code != 0 {
		t.Fatalf("%s: exit %d: %s", query, code, text)
	}
	return strings.TrimSpace(string(text))
}

func chRows(t *testing.T, ctx context.Context, server *testcontainers.CH, table string) uint64 {
	t.Helper()
	return chCount(t, ctx, server, "SELECT count() FROM "+chDest+"."+table)
}

func chStages(t *testing.T, ctx context.Context, server *testcontainers.CH) uint64 {
	t.Helper()
	return chCount(t, ctx, server, "SELECT count() FROM system.tables WHERE database = '"+chDest+"' AND name LIKE '__filament_stage_%'")
}

// Replacement stages are created from the source schema and do not inherit
// destination constraints. Install the CHECK after creation and before Apply.
type constrainedSink struct {
	*chsink.Sink
	t      *testing.T
	server *testcontainers.CH
}

func (s *constrainedSink) EnsureSchema(ctx context.Context, resource string, schema filament.RecordSchema) error {
	if err := s.Sink.EnsureSchema(ctx, resource, schema); err != nil || resource != "iso_ch_b" {
		return err
	}
	// Only the replacement for iso_ch_b has a numeric column named n.
	stage := chQuery(s.t, ctx, s.server, "SELECT table FROM system.columns WHERE database = '"+chDest+"' AND startsWith(table, '__filament_stage_') AND name = 'n'")
	chQuery(s.t, ctx, s.server, "ALTER TABLE "+chDest+"."+stage+" ADD CONSTRAINT limit_b CHECK id <= 300")
	return nil
}

func runToClickHouse(t *testing.T, ctx context.Context, pg *testcontainers.PG, server *testcontainers.CH, isolate bool, parallelism int) events.Fact {
	t.Helper()
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("clickhouse", func() filament.Sink { return &constrainedSink{Sink: chsink.New(), t: t, server: server} })
	spec := filament.RunSpec{
		Tenant: "t1", Run: filament.RunID(fmt.Sprintf("iso-ch-%v-%d", isolate, parallelism)),
		Source:    filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "shard_pages": 1}},
		Sink:      filament.Ref{Connector: "clickhouse", Config: map[string]any{"dsn": server.DSN, "database": chDest}},
		Resources: []string{"iso_ch_a", "iso_ch_b", "iso_ch_c", "iso_ch_d"},
		IngestionTypes: map[string]filament.IngestionType{
			"iso_ch_a": filament.IngestionFullReplace,
			"iso_ch_b": filament.IngestionFullReplace,
			"iso_ch_c": filament.IngestionFullAppend,
			"iso_ch_d": filament.IngestionFullAppend,
		},
		Options: filament.RunOptions{IsolateResourceFailures: isolate, SnapshotParallelism: parallelism, BatchMaxRows: 50},
	}
	return testutil.RunToTerminal(t, ctx, sources, sinks, spec)
}

func TestClickHouseRunIsolatesSinkFailures(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	server := testcontainers.ClickHouse(t)

	t.Run("strict", func(t *testing.T) {
		seedClickHouse(t, ctx, pg, server)
		f := runToClickHouse(t, ctx, pg, server, false, 1)
		if failed, ok := f.Data.(events.RunFailedEvent); !ok || failed.ErrorType != "sink_write" || !strings.Contains(failed.Error, "limit_b") {
			t.Fatalf("terminal = %#v, want sink_write failure from limit_b", f.Data)
		}
		if b := chRows(t, ctx, server, "iso_ch_b"); b != 7 {
			t.Fatalf("destination b = %d, want its 7 earlier rows", b)
		}
		if n := chStages(t, ctx, server); n != 0 {
			t.Fatalf("%d stage tables left behind", n)
		}
	})
	for _, parallelism := range []int{1, 4} {
		t.Run(fmt.Sprintf("parallelism=%d", parallelism), func(t *testing.T) {
			seedClickHouse(t, ctx, pg, server)
			f := runToClickHouse(t, ctx, pg, server, true, parallelism)
			done, ok := f.Data.(events.RunCompletedEvent)
			if !ok {
				t.Fatalf("terminal = %#v, want run.completed", f.Data)
			}
			if !slices.Equal(done.FailedResources, []string{"iso_ch_b", "iso_ch_d"}) {
				t.Fatalf("failed resources = %v, want iso_ch_b and iso_ch_d", done.FailedResources)
			}
			// iso_ch_b staged 300 replacement rows before failing; the
			// aborted stage is never promoted, so they must not count.
			if done.Records != 1000 {
				t.Fatalf("records = %d, want 1000", done.Records)
			}
			if a, c := chRows(t, ctx, server, "iso_ch_a"), chRows(t, ctx, server, "iso_ch_c"); a != 500 || c != 500 {
				t.Fatalf("destination a=%d c=%d, want 500 each", a, c)
			}
			if b := chRows(t, ctx, server, "iso_ch_b"); b != 7 {
				t.Fatalf("destination b = %d, want its 7 earlier rows untouched", b)
			}
			if old := chCount(t, ctx, server, "SELECT count() FROM "+chDest+".iso_ch_b WHERE v = 'old'"); old != 7 {
				t.Fatalf("destination b holds %d earlier rows, want 7", old)
			}
			if d := chRows(t, ctx, server, "iso_ch_d"); d != 0 {
				t.Fatalf("destination d = %d, want 0", d)
			}
			if n := chStages(t, ctx, server); n != 0 {
				t.Fatalf("%d stage tables left behind", n)
			}
		})
	}
}
