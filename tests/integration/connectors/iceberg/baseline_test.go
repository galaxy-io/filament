//go:build integration

// Package iceberg runs the pipeline into a real Iceberg table, over a local
// SQLite catalog and a file warehouse.
package iceberg

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/iceberg-go"
	"github.com/apache/iceberg-go/catalog"
	"github.com/apache/iceberg-go/table"
	_ "modernc.org/sqlite" // database/sql driver for the local catalog

	"github.com/galaxy-io/filament"
	icebergsink "github.com/galaxy-io/filament/connectors/iceberg/sink"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/transform"
)

var events = rowmodel.Schema{
	Resource: "events",
	Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "note", Logical: rowmodel.LogicalString},
	},
	PrimaryKey: []string{"id"},
}

// A baseline's first window empties the table, then lands its rows. A table the
// pipeline transforms loses its known-new mark, as do all of a source's rows
// that cannot date them, so those rows follow the truncate unmarked.
func TestBaselineWindowReplacesTable(t *testing.T) {
	const transformed = `{"version":1,"resources":{"events":{"steps":[{"compute":{"note":{"upper":[{"col":"note"}]}}}]}}}`
	for name, tc := range map[string]struct {
		transform string
		landing   string
		note      string
		snapshots int
	}{
		"marked":      {landing: "w0", note: "note", snapshots: 1},
		"unmarked":    {note: "note", snapshots: 2},
		"transformed": {transform: transformed, landing: "w0", note: "NOTE", snapshots: 2},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWarehouse(t)
			w.epoch(t, nil, func(p *pipeline.Pipeline) { window(t, p, false, "", 1000, 1010) })
			before := len(w.table(t).Metadata().Snapshots())

			var def *transform.Definition
			if tc.transform != "" {
				var err error
				if def, err = transform.Parse([]byte(tc.transform)); err != nil {
					t.Fatal(err)
				}
			}
			w.epoch(t, def, func(p *pipeline.Pipeline) { window(t, p, true, tc.landing, 0, 10) })

			ids, notes := w.rows(t)
			if want := []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}; !slices.Equal(ids, want) {
				t.Fatalf("ids = %v, want %v", ids, want)
			}
			if want := slices.Repeat([]string{tc.note}, 10); !slices.Equal(notes, want) {
				t.Fatalf("notes = %v, want %v", notes, want)
			}
			if got := len(w.table(t).Metadata().Snapshots()) - before; got != tc.snapshots {
				t.Fatalf("window made %d snapshots, want %d", got, tc.snapshots)
			}
		})
	}
}

type warehouse struct {
	schema        rowmodel.Schema
	mode          string
	uri, location string
	policy        filament.WritePolicy
}

func newWarehouse(t *testing.T) *warehouse {
	t.Helper()
	dir := t.TempDir()
	policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	policy.Resource, policy.Keys = "events", []string{"id"}
	return &warehouse{
		schema:   events,
		uri:      "file:" + filepath.Join(dir, "catalog.db") + "?_pragma=busy_timeout(10000)",
		location: "file://" + filepath.Join(dir, "warehouse"),
		policy:   policy,
	}
}

// epoch commits what write sends through a stream pipeline.
func (w *warehouse) epoch(t *testing.T, def *transform.Definition, write func(*pipeline.Pipeline)) {
	t.Helper()
	ctx := t.Context()
	policies := map[string]filament.WritePolicy{"events": w.policy}
	sink := icebergsink.New()
	if err := sink.Open(ctx, filament.RunSpec{
		Run: "baseline", StartedAt: time.Now(), Resources: []string{"events"}, WritePolicies: policies,
		Sink: filament.Ref{Connector: "iceberg", Config: map[string]any{
			"namespace": "test", "update_mode": w.mode,
			"catalog": map[string]any{
				"provider": "generic", "type": "sql", "uri": w.uri, "warehouse": w.location,
				"properties": map[string]any{"sql.driver": "sqlite", "sql.dialect": "sqlite", "init_catalog_tables": "true"},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sink.Close(context.WithoutCancel(ctx)) }()
	if err := sink.EnsureSchema(ctx, "events", w.schema); err != nil {
		t.Fatal(err)
	}
	live, err := sink.DestinationColumns(ctx, "events")
	if err != nil || len(live.Fields) != len(w.schema.Fields) {
		t.Fatalf("live table: %+v, %v", live, err)
	}
	if err := sink.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	p, err := pipeline.NewStream(pipeline.Config{
		Sink: sink, Options: filament.RunOptions{BatchMaxRows: 4}, Transform: def, WritePolicies: policies,
	}, filament.OrderingNone)
	if err != nil {
		t.Fatal(err)
	}
	p.Start(ctx)
	write(p)
	p.CloseIngest(nil)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// window sends ids [start, end) as one source transaction, with the baseline
// controls asked for.
func window(t *testing.T, p *pipeline.Pipeline, truncate bool, landing string, start, end int64) {
	t.Helper()
	control := func(c rowmodel.Control) {
		t.Helper()
		c.Domain = rowmodel.DomainKey{Incarnation: "source", Domain: "log"}
		c.Position = rowmodel.Position{Codec: "opaque", Value: []byte("1")}
		if _, err := p.Barrier(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := p.Records().Builder("events", 0, events)
	if err != nil {
		t.Fatal(err)
	}
	control(rowmodel.Control{Kind: rowmodel.TxnBegin, TxnID: "window"})
	if truncate {
		control(rowmodel.Control{Kind: rowmodel.Truncate, Resource: "events"})
	}
	if landing != "" {
		control(rowmodel.Control{Kind: rowmodel.KnownNewKeys, Resource: "events", Landing: landing})
	}
	for id := start; id < end; id++ {
		rows.Int64(id)
		rows.String("note")
		if err := rows.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	control(rowmodel.Control{Kind: rowmodel.TxnEnd, TxnID: "window"})
}

func (w *warehouse) table(t *testing.T) *table.Table {
	t.Helper()
	cat, err := catalog.Load(t.Context(), "iceberg", iceberg.Properties{
		"type": "sql", "uri": w.uri, "warehouse": w.location, "sql.driver": "sqlite", "sql.dialect": "sqlite",
	})
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := cat.LoadTable(t.Context(), table.Identifier{"test", "events"})
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

// rows reads the table's ids, sorted, and its notes.
func (w *warehouse) rows(t *testing.T) ([]int64, []string) {
	t.Helper()
	_, records, err := w.table(t).Scan().ToArrowRecords(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	var notes []string
	for rec, err := range records {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.Column(0).(*array.Int64).Int64Values()...)
		for i := range int(rec.NumRows()) {
			notes = append(notes, rec.Column(1).ValueStr(i))
		}
		rec.Release()
	}
	slices.Sort(ids)
	return ids, notes
}
