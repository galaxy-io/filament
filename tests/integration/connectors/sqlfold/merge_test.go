//go:build integration

package sqlfold_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	mysql "github.com/galaxy-io/filament/connectors/mysql/sink"
	postgres "github.com/galaxy-io/filament/connectors/postgres/sink"
	sqlserver "github.com/galaxy-io/filament/connectors/sqlserver/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

type (
	scanner     interface{ Scan(...any) error }
	destination interface {
		filament.Sink
		EnsureSchema(context.Context, string, rowmodel.Schema) error
	}
)

func TestSQLPartialMerge(t *testing.T) {
	t.Run("Postgres", func(t *testing.T) {
		db := testcontainers.SharedPostgres(t)
		exercise(t, postgres.New(), map[string]any{"dsn": db.DSN(), "schema": "landing"}, func(q string) scanner { return db.Pool().QueryRow(t.Context(), q) }, "landing.")
	})
	t.Run("MySQL", func(t *testing.T) {
		db := testcontainers.SharedMySQL(t)
		exercise(t, mysql.New(), map[string]any{"dsn": db.DSN, "database": db.Database}, func(q string) scanner { return db.DB.QueryRowContext(t.Context(), q) }, "")
	})
	for _, version := range testcontainers.MariaDBVersions {
		t.Run("MariaDB "+version.Name, func(t *testing.T) {
			db := testcontainers.SharedMariaDB(t, version)
			exercise(t, mysql.NewMariaDB(), map[string]any{"dsn": db.DSN, "database": db.Database}, func(q string) scanner { return db.DB.QueryRowContext(t.Context(), q) }, "")
		})
	}
	t.Run("SQLServer", func(t *testing.T) {
		db := testcontainers.MSSQLContainer(t)
		exercise(t, sqlserver.New(), map[string]any{"connection_method": "url", "dsn": db.DSN, "schema": "landing"}, func(q string) scanner { return db.DB.QueryRowContext(t.Context(), q) }, "landing.")
	})
}

type receiver struct{ batch *arrowbatch.Batch }

func (r *receiver) Chunk(b *arrowbatch.Batch) error { r.batch = b; return nil }
func (*receiver) Drained(rowmodel.Meta, int) error  { return nil }

type change struct {
	id      int64
	a, b    string
	op      rowmodel.Operation
	inherit []int
}

func exercise(t *testing.T, s destination, cfg map[string]any, query func(string) scanner, prefix string) {
	ctx := t.Context()
	const resource = "partial_records"
	schema := rowmodel.Schema{Resource: resource, PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "a", Logical: rowmodel.LogicalString, Nullable: true}, {Name: "b", Logical: rowmodel.LogicalString, Nullable: true},
	}}
	policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	policy.Keys = schema.PrimaryKey
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Open(ctx, filament.RunSpec{Run: "partial", Sink: filament.Ref{Config: cfg}, WritePolicies: map[string]filament.WritePolicy{resource: policy}}))
	defer s.Close(ctx)
	must(s.EnsureSchema(ctx, resource, schema))
	must(s.Begin(ctx))
	apply := func(changes ...change) error {
		t.Helper()
		var r receiver
		writer := arrowbatch.NewBuilder(arrowbatch.Schema(schema), memory.DefaultAllocator, arrowbatch.Options{MaxRows: 100}, &r)
		defer writer.Close()
		for _, c := range changes {
			writer.Int64(c.id)
			for _, v := range []string{c.a, c.b} {
				if v == "" {
					writer.Null()
				} else {
					writer.String(v)
				}
			}
			must(writer.EndRow(rowmodel.Meta{Op: c.op, Unchanged: c.inherit}))
		}
		must(writer.Flush())
		defer r.batch.Release()
		r.batch.Resource = resource
		_, err := s.Apply(ctx, r.batch, filament.ApplyOptions{Policy: policy})
		return err
	}
	const insert, update, del = rowmodel.OpInsert, rowmodel.OpUpdate, rowmodel.OpDelete
	must(apply(change{1, "before", "keep", insert, nil}, change{2, "x", "y", insert, nil}))
	for range 2 {
		must(apply(
			change{1, "first", "", update, []int{2}},
			change{2, "", "new", update, []int{1}},
			change{1, "", "", update, []int{2}},
			change{1, "", "", update, []int{1, 2}},
			change{4, "original", "old", insert, nil},
			change{4, "assigned", "", update, []int{2}},
			change{4, "", "latest", update, []int{1}},
		))
		must(apply(change{2, "", "", del, nil}, change{2, "after", "fresh", insert, nil}, change{2, "", "final", update, []int{1}}))
	}
	check := func() {
		var a sql.NullString
		var b string
		must(query("SELECT a,b FROM "+prefix+resource+" WHERE id=4").Scan(&a, &b))
		if !a.Valid || a.String != "assigned" || b != "latest" {
			t.Fatalf("last assignments: %v %q", a, b)
		}
		must(query("SELECT a,b FROM "+prefix+resource+" WHERE id=1").Scan(&a, &b))
		if a.Valid || b != "keep" {
			t.Fatalf("null/inheritance: %v %q", a, b)
		}
		must(query("SELECT a,b FROM "+prefix+resource+" WHERE id=2").Scan(&a, &b))
		if !a.Valid || a.String != "after" || b != "final" {
			t.Fatalf("reinsert: %v %q", a, b)
		}
	}
	check()
	err := apply(change{1, "corrupt", "", update, []int{2}}, change{3, "", "no base", update, []int{1}})
	if err == nil || !strings.Contains(err.Error(), "predecessor") {
		t.Fatalf("missing predecessor: %v", err)
	}
	must(s.Abort(ctx))
	check()
}

// Force both writes through one PostgreSQL session so its temp tables survive
// across batches, even when the resource or the set of columns changes.
func TestPostgresPartialStageReuse(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"long names", strings.Repeat("a", 50) + "x", strings.Repeat("a", 50) + "y"},
		{"new column", "evolving", "evolving"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := testcontainers.SharedPostgres(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
			policy.Keys = []string{"id"}
			s := postgres.New()
			cfg := map[string]any{"dsn": db.DSN() + "&pool_max_conns=1", "schema": "landing"}
			must(s.Open(ctx, filament.RunSpec{Run: "partial", Sink: filament.Ref{Config: cfg}, WritePolicies: map[string]filament.WritePolicy{"": policy}}))
			defer s.Close(ctx)
			model := rowmodel.Schema{Resource: tc.first, PrimaryKey: policy.Keys, Fields: []rowmodel.Field{
				{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "note", Logical: rowmodel.LogicalString},
			}}
			apply := func() {
				t.Helper()
				var r receiver
				w := arrowbatch.NewBuilder(arrowbatch.Schema(model), nil, arrowbatch.Options{MaxRows: 1}, &r)
				defer w.Close()
				w.Int64(1)
				w.Null()
				if len(model.Fields) == 3 {
					w.String("updated")
				}
				must(w.EndRow(rowmodel.Meta{Op: rowmodel.OpUpdate, Unchanged: []int{1}}))
				defer r.batch.Release()
				r.batch.Resource = model.Resource
				_, err := s.Apply(ctx, r.batch, filament.ApplyOptions{Policy: policy})
				must(err)
			}
			seed := func() {
				t.Helper()
				_, err := db.Pool().Exec(ctx, "INSERT INTO landing."+model.Resource+" (id,note) VALUES (1,'keep')")
				must(err)
			}
			must(s.EnsureSchema(ctx, model.Resource, model))
			seed()
			must(s.Begin(ctx))
			apply()
			model.Resource = tc.second
			model.Fields = append(model.Fields, rowmodel.Field{Name: "status", Logical: rowmodel.LogicalString, Nullable: true})
			must(s.EnsureSchema(ctx, model.Resource, model))
			if tc.first != tc.second {
				seed()
			}
			apply()
			apply()
			must(s.Commit(ctx))
			var note, status string
			must(db.Pool().QueryRow(ctx, "SELECT note,status FROM landing."+model.Resource+" WHERE id=1").Scan(&note, &status))
			if note != "keep" || status != "updated" {
				t.Fatalf("got note=%q status=%q", note, status)
			}
		})
	}
}
