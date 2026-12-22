//go:build integration

package conformance_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

func TestPostgresReplacementConstraintIsolation(t *testing.T) {
	ctx := t.Context()
	pg := testcontainers.Postgres(t)
	_, err := pg.Pool().Exec(ctx, `
CREATE SCHEMA warehouse;
CREATE DOMAIN warehouse.positive AS int CHECK (VALUE > 0);
CREATE TABLE public.good(id int PRIMARY KEY);
CREATE TABLE public.bad_copy(id int PRIMARY KEY);
CREATE TABLE public.bad_insert(id int PRIMARY KEY);
CREATE TABLE warehouse.good(id int PRIMARY KEY);
CREATE TABLE warehouse.bad_copy(id warehouse.positive PRIMARY KEY);
CREATE TABLE warehouse.bad_insert(id int PRIMARY KEY CHECK (id > 0));
INSERT INTO public.good VALUES(1),(2);
INSERT INTO public.bad_copy VALUES(-1);
INSERT INTO public.bad_insert VALUES(-1);
INSERT INTO warehouse.good VALUES(9);
INSERT INTO warehouse.bad_copy VALUES(9);
INSERT INTO warehouse.bad_insert VALUES(9);`)
	if err != nil {
		t.Fatal(err)
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })
	spec := filament.RunSpec{
		Run:       "limited",
		Source:    filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "public"}},
		Sink:      filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "warehouse"}},
		Resources: []string{"good", "bad_copy", "bad_insert"},
		Options:   filament.RunOptions{IsolateResourceFailures: true, MaxFailedResources: 1, SnapshotParallelism: 1, BatchMaxRows: 1},
	}
	got := runPair(t, ctx, sources, sinks, spec)
	var unchanged bool
	err = pg.Pool().QueryRow(ctx, "SELECT count(*)=1 AND bool_and(id=9) FROM warehouse.good").Scan(&unchanged)
	if err != nil || !unchanged || got.terminal != events.RunFailed.Name() || !strings.Contains(got.err, "more than the limit") {
		t.Fatalf("limit: unchanged=%v err=%v outcome=%+v", unchanged, err, got)
	}
	spec.Run = "isolated"
	spec.Options.MaxFailedResources = 0
	got = runPair(t, ctx, sources, sinks, spec)
	var preserved bool
	err = pg.Pool().QueryRow(ctx, `SELECT (SELECT array_agg(id ORDER BY id)=ARRAY[1,2] FROM warehouse.good)
 AND (SELECT count(*)=1 AND bool_and(id=9) FROM warehouse.bad_copy)
 AND (SELECT count(*)=1 AND bool_and(id=9) FROM warehouse.bad_insert)`).Scan(&preserved)
	if err != nil || !preserved || got.terminal != events.RunCompleted.Name() || !slices.Equal(got.failed, []string{"bad_copy", "bad_insert"}) {
		t.Fatalf("preserved=%v err=%v outcome=%+v", preserved, err, got)
	}
}

func TestPostgresIsolatedReplacement(t *testing.T) {
	ctx := t.Context()
	pg := testcontainers.Postgres(t)
	exec := func(sql string) {
		t.Helper()
		if _, err := pg.Pool().Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE public.orders(id int PRIMARY KEY, amount numeric(8,2) NOT NULL);
 CREATE TABLE public.invoices(id int PRIMARY KEY);
 CREATE TABLE public.removed(id int PRIMARY KEY);
 INSERT INTO public.orders VALUES(1,99.88);
 INSERT INTO public.invoices VALUES(1);
 INSERT INTO public.removed VALUES(1);`)
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })
	spec := filament.RunSpec{
		Run:       "baseline",
		Source:    filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "public"}},
		Sink:      filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "warehouse"}},
		Resources: []string{"orders", "invoices", "removed"},
		Options:   filament.RunOptions{IsolateResourceFailures: true, SnapshotParallelism: 1},
	}
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunCompleted.Name() {
		t.Fatal(got)
	}
	exec(`ALTER TABLE public.orders ALTER COLUMN amount TYPE numeric(14,4);
 UPDATE public.orders SET amount=1;
 INSERT INTO public.orders VALUES(2,1234567.8912);
 INSERT INTO public.invoices VALUES(2);
 DELETE FROM public.removed;`)
	spec.Run = "strict"
	spec.Options.IsolateResourceFailures = false
	if got := runPair(t, ctx, sources, sinks, spec); got.terminal != events.RunFailed.Name() || !strings.Contains(got.err, "decimal.overflow") {
		t.Fatalf("strict run: %+v", got)
	}
	var preserved bool
	if err := pg.Pool().QueryRow(ctx, `SELECT (SELECT count(*)=1 AND bool_and(amount=99.88) FROM warehouse.orders)
 AND (SELECT count(*)=1 FROM warehouse.invoices) AND (SELECT count(*)=1 FROM warehouse.removed)`).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("strict failure changed prior rows: %v", err)
	}
	spec.Options.IsolateResourceFailures = true
	for _, test := range []struct {
		name filament.RunID
		rows int
	}{{"first", 100}, {"later", 1}} {
		spec.Run = test.name
		spec.Options.BatchMaxRows = test.rows
		got := runPair(t, ctx, sources, sinks, spec)
		var previous, healthy, empty bool
		err := pg.Pool().QueryRow(ctx, `SELECT (SELECT count(*)=1 AND bool_and(id=1 AND amount=99.88) FROM warehouse.orders),
 (SELECT count(*)=2 FROM warehouse.invoices), NOT EXISTS(SELECT FROM warehouse.removed)`).Scan(&previous, &healthy, &empty)
		if err != nil || !previous || !healthy || !empty || got.terminal != events.RunCompleted.Name() || !slices.Equal(got.failed, []string{"orders"}) || !strings.Contains(got.failure, "decimal.overflow") {
			t.Fatalf("%s: previous=%v healthy=%v empty=%v err=%v outcome=%+v", test.name, previous, healthy, empty, err, got)
		}
	}
}
