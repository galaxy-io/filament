//go:build integration

package conformance_test

import (
	"testing"

	"github.com/galaxy-io/filament"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

func TestArrayAndEnumConformance(t *testing.T) {
	ctx := t.Context()
	pg := testcontainers.Postgres(t)
	_, err := pg.Pool().Exec(ctx, `CREATE SCHEMA landing;
 CREATE TYPE landing.color AS ENUM ('red','green');
 CREATE TABLE public.examples(id bigint PRIMARY KEY, labels text[], amounts numeric[], hundreds numeric, tiny numeric, shade text, palette text[], doc json);
 CREATE TABLE landing.examples(id bigint PRIMARY KEY, labels varchar(2)[], amounts numeric(5,2)[], hundreds numeric(3,-2), tiny numeric(2,4), shade landing.color, palette landing.color[], doc json NOT NULL);
 INSERT INTO public.examples VALUES(1,'[0:1][2:3]={{"éa,b",NULL},{xy,abc}}','{1.235,1000,NaN}', -1250, 0.00125, 'blue','{green,blue,NULL}', '["\u0000",1e1000000]');`)
	if err != nil {
		t.Fatal(err)
	}
	sources, sinks := registry.NewSources(), registry.NewSinks()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })
	got := runPair(t, ctx, sources, sinks, filament.RunSpec{Run: "arrays", Source: filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "public"}}, Sink: filament.Ref{Connector: "postgres", Config: map[string]any{"dsn": pg.DSN(), "schema": "landing"}}, Resources: []string{"examples"}})
	if got.terminal != events.RunCompleted.Name() {
		t.Fatal(got.err)
	}
	for _, key := range []string{"hundreds/decimal.scale/round", "tiny/decimal.scale/round", "labels/text.length/truncate", "amounts/decimal.scale/round", "amounts/decimal.overflow/null", "shade/enum.invalid/null", "palette/enum.invalid/null"} {
		if got.altered[key] != 1 {
			t.Fatalf("%s: %v", key, got.altered)
		}
	}
	var ok bool
	err = pg.Pool().QueryRow(ctx, `SELECT hundreds=-1300 AND tiny=0.0013 AND labels::text='[0:1][2:3]={{éa,NULL},{xy,ab}}' AND amounts::text='{1.24,NULL,NaN}' AND shade IS NULL AND palette::text='{green,NULL,NULL}' AND doc::text='["\u0000",1e1000000]' FROM landing.examples`).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("array result: %v, %v", ok, err)
	}
}
