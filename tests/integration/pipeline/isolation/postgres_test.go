//go:build integration

// Package isolation_test tests bounded database runs that isolate
// resource failures, end to end through runner.RunOne.
package isolation_test

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

const (
	reader = "iso_e2e_reader"
	dest   = "iso_e2e_dst"
)

// seed creates four 500-row tables. The reader role may not SELECT iso_e2e_d,
// and the destination table for iso_e2e_b accepts two batches before its CHECK fails.
func seed(t *testing.T, ctx context.Context, pg *testcontainers.PG) {
	t.Helper()
	ddl := fmt.Sprintf(`
		DROP SCHEMA IF EXISTS %[2]s CASCADE;
		CREATE SCHEMA %[2]s;
		CREATE TABLE %[2]s.iso_e2e_b (id bigint, v text CHECK (id <= 100));
		CREATE TABLE IF NOT EXISTS iso_e2e_a (id bigint PRIMARY KEY, v text);
		CREATE TABLE IF NOT EXISTS iso_e2e_b (id bigint PRIMARY KEY, v text);
		CREATE TABLE IF NOT EXISTS iso_e2e_c (id bigint PRIMARY KEY, v text);
		CREATE TABLE IF NOT EXISTS iso_e2e_d (id bigint PRIMARY KEY, v text);
		TRUNCATE iso_e2e_a, iso_e2e_b, iso_e2e_c, iso_e2e_d;
		INSERT INTO iso_e2e_a SELECT g, 'a' FROM generate_series(1, 500) g;
		INSERT INTO iso_e2e_b SELECT g, 'b' FROM generate_series(1, 500) g;
		INSERT INTO iso_e2e_c SELECT g, 'c' FROM generate_series(1, 500) g;
		INSERT INTO iso_e2e_d SELECT g, 'd' FROM generate_series(1, 500) g;
		DO $$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN
				CREATE ROLE %[1]s LOGIN PASSWORD 'iso';
			END IF;
		END $$;
		GRANT USAGE ON SCHEMA public TO %[1]s;
		GRANT SELECT ON iso_e2e_a, iso_e2e_b, iso_e2e_c TO %[1]s;`, reader, dest)
	if _, err := pg.Pool().Exec(ctx, ddl); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func readerDSN(t *testing.T, pg *testcontainers.PG) string {
	t.Helper()
	u, err := url.Parse(pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(reader, "iso")
	return u.String()
}

func count(t *testing.T, ctx context.Context, pg *testcontainers.PG, table string) int {
	t.Helper()
	var n int
	if err := pg.Pool().QueryRow(ctx, "SELECT count(*) FROM "+dest+"."+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func run(t *testing.T, ctx context.Context, pg *testcontainers.PG, isolate bool, parallelism int) events.Fact {
	t.Helper()
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })
	spec := filament.RunSpec{
		Tenant: "t1", Run: filament.RunID(fmt.Sprintf("iso-%v-%d", isolate, parallelism)),
		Source:         filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": readerDSN(t, pg), "shard_pages": 128}},
		Sink:           filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": dest}},
		Resources:      []string{"iso_e2e_a", "iso_e2e_b", "iso_e2e_c", "iso_e2e_d"},
		IngestionTypes: map[string]filament.IngestionType{"": filament.IngestionFullReplace},
		Options:        filament.RunOptions{IsolateResourceFailures: isolate, SnapshotParallelism: parallelism, BatchMaxRows: 50},
	}
	if !isolate {
		// Exercise exactly one failure so source planning cannot race a sink write.
		spec.Resources = []string{"iso_e2e_a", "iso_e2e_d"}
	}
	return testutil.RunToTerminal(t, ctx, sources, sinks, spec)
}

func TestPostgresRunIsolatesSourceAndSinkFailures(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	for _, parallelism := range []int{1, 4} {
		t.Run(fmt.Sprintf("parallelism=%d", parallelism), func(t *testing.T) {
			seed(t, ctx, pg)
			f := run(t, ctx, pg, true, parallelism)
			done, ok := f.Data.(events.RunCompletedEvent)
			if !ok {
				t.Fatalf("terminal = %#v, want run.completed", f.Data)
			}
			if !slices.Equal(done.FailedResources, []string{"iso_e2e_b", "iso_e2e_d"}) {
				t.Fatalf("failed resources = %v, want iso_e2e_b and iso_e2e_d", done.FailedResources)
			}
			if done.Records != 1000 {
				t.Fatalf("records = %d, want 1000", done.Records)
			}
			if a, c := count(t, ctx, pg, "iso_e2e_a"), count(t, ctx, pg, "iso_e2e_c"); a != 500 || c != 500 {
				t.Fatalf("destination a=%d c=%d, want 500 each", a, c)
			}
			if b := count(t, ctx, pg, "iso_e2e_b"); b != 0 {
				t.Fatalf("destination b = %d, want 0", b)
			}
		})
	}
}

func TestPostgresRunStrictStillFails(t *testing.T) {
	ctx := context.Background()
	pg := testcontainers.SharedPostgres(t)
	seed(t, ctx, pg)
	f := run(t, ctx, pg, false, 1)
	if failed, ok := f.Data.(events.RunFailedEvent); !ok || failed.ErrorType != "source_read" || !strings.Contains(failed.Error, "42501") {
		t.Fatalf("terminal = %#v, want source_read failure containing 42501", f.Data)
	}
}

func TestPostgresIsolatesPlanningFailures(t *testing.T) {
	pg := testcontainers.SharedPostgres(t)
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })
	checkPlanning(t, sources, sinks, "iso_e2e_d", filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": readerDSN(t, pg)}}, filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": dest}}, func(t *testing.T) {
		seed(t, t.Context(), pg)
		if _, err := pg.Pool().Exec(t.Context(), "CREATE TABLE IF NOT EXISTS iso_e2e_keyless (id bigint NOT NULL); GRANT SELECT ON iso_e2e_keyless TO "+reader); err != nil {
			t.Fatal(err)
		}
	})
}
