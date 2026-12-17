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
