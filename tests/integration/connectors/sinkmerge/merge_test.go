//go:build integration

// Package sinkmerge checks that each SQL sink's CDC merge leaves the table
// that applying every change in order would. The sinks fold a batch in one
// pass, the last operation per key deciding, so the stream here repeats keys
// within and across batches and mixes every order of insert, update and
// delete.
package sinkmerge_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

var schema = rowmodel.Schema{
	Resource:   "merged",
	PrimaryKey: []string{"k", "g"},
	Fields: []rowmodel.Field{
		{Name: "k", Logical: rowmodel.LogicalInt64},
		{Name: "g", Logical: rowmodel.LogicalInt32},
		{Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
		{Name: "s", Logical: rowmodel.LogicalString, Nullable: true},
	},
}

// stream returns batches of random changes over a small key space, and the
// table applying them in order leaves, as "k|g|v|s" lines.
func stream(seed uint64, batches, rows, keys int) ([][][]any, [][]rowmodel.Operation, map[string]string) {
	rng := rand.New(rand.NewPCG(seed, 1))
	model := map[string]string{}
	var values [][][]any
	var ops [][]rowmodel.Operation
	n := 0
	for range batches {
		var bv [][]any
		var bo []rowmodel.Operation
		for range rows {
			k, g := int64(rng.IntN(keys)), int32(rng.IntN(2)) //nolint:gosec // 0 or 1
			id := fmt.Sprintf("%d|%d", k, g)
			n++
			switch rng.IntN(5) {
			case 0, 1:
				bv = append(bv, []any{k, g, nil, nil})
				bo = append(bo, rowmodel.OpDelete)
				delete(model, id)
			default:
				op := rowmodel.OpInsert
				if rng.IntN(2) == 0 {
					op = rowmodel.OpUpdate
				}
				var v, s any = int64(n), fmt.Sprintf("row %d", n)
				vs, ss := fmt.Sprint(n), fmt.Sprintf("row %d", n)
				if rng.IntN(4) == 0 {
					v, vs = nil, "null"
				}
				if rng.IntN(4) == 0 {
					s, ss = nil, "null"
				}
				bv = append(bv, []any{k, g, v, s})
				bo = append(bo, op)
				model[id] = id + "|" + vs + "|" + ss
			}
		}
		values = append(values, bv)
		ops = append(ops, bo)
	}
	return values, ops, model
}

type target struct {
	name     string
	resource string
	setup    func(ctx context.Context) error
	sink     func() filament.Sink
	config   map[string]any
	read     func(ctx context.Context) (map[string]string, error)
}

func TestMergeMatchesInOrderApplication(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	pg := testcontainers.Postgres(t)
	my := testcontainers.SharedMySQL(t)
	mysqlConfig := map[string]any{"dsn": my.DSN, "database": "landing"}
	targets := []target{
		{"postgres", "merged", nil, func() filament.Sink { return pgsink.New() }, map[string]any{"dsn": pg.DSN(), "schema": "landing"}, readPG(pg.Pool(), "landing.merged")},
		// Integer keys take the MySQL sink's direct path, which finds each
		// key's last row in Go.
		{"mysql", "merged", nil, func() filament.Sink { return mysqlsink.New() }, mysqlConfig, readSQL(my.DB, "landing.merged")},
		// A text key column compares by collation, so the same stream folds
		// through the temp table in SQL.
		{"mysql_text_key", "merged_text", func(ctx context.Context) error {
			_, err := my.DB.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS landing")
			if err == nil {
				_, err = my.DB.ExecContext(ctx, "CREATE TABLE landing.merged_text (k bigint NOT NULL, g varchar(10) NOT NULL, v bigint NULL, s longtext NULL, PRIMARY KEY (k, g))")
			}
			return err
		}, func() filament.Sink { return mysqlsink.New() }, mysqlConfig, readSQL(my.DB, "landing.merged_text")},
	}
	for _, version := range testcontainers.MariaDBVersions {
		maria := testcontainers.SharedMariaDB(t, version)
		config := map[string]any{"dsn": maria.DSN, "database": "landing"}
		name := "mariadb_" + version.Name
		targets = append(targets,
			target{name, "merged", nil, func() filament.Sink { return mysqlsink.NewMariaDB() }, config, readSQL(maria.DB, "landing.merged")},
			target{name + "_text_key", "merged_text", func(ctx context.Context) error {
				_, err := maria.DB.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS landing")
				if err == nil {
					_, err = maria.DB.ExecContext(ctx, "CREATE TABLE landing.merged_text (k bigint NOT NULL, g varchar(10) NOT NULL, v bigint NULL, s longtext NULL, PRIMARY KEY (k, g))")
				}
				return err
			}, func() filament.Sink { return mysqlsink.NewMariaDB() }, config, readSQL(maria.DB, "landing.merged_text")})
	}
	values, ops, want := stream(42, 6, 500, 60)
	for _, tgt := range targets {
		t.Run(tgt.name, func(t *testing.T) {
			schema := schema
			schema.Resource = tgt.resource
			if tgt.setup != nil {
				if err := tgt.setup(ctx); err != nil {
					t.Fatal(err)
				}
			}
			policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
			policy.Keys = schema.PrimaryKey
			s := tgt.sink()
			run := filament.RunSpec{
				Run:           "merge-equivalence",
				Sink:          filament.Ref{Connector: tgt.sink().Name(), Config: tgt.config},
				WritePolicies: map[string]filament.WritePolicy{schema.Resource: policy},
			}
			if err := s.Open(ctx, run); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(ctx) }()
			if err := s.(filament.Schematized).EnsureSchema(ctx, schema.Resource, schema); err != nil {
				t.Fatal(err)
			}
			if err := s.Begin(ctx); err != nil {
				t.Fatal(err)
			}
			for i := range values {
				b := testutil.BuildBatch(schema.Resource, schema, values[i], ops[i])
				b.Seq = uint64(i) //nolint:gosec // small index
				_, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy})
				b.Release()
				if err != nil {
					t.Fatalf("batch %d: %v", i, err)
				}
			}
			if err := s.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := tgt.read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(got, want) {
				for _, k := range slices.Sorted(maps.Keys(want)) {
					if got[k] != want[k] {
						t.Errorf("key %s: got %q, want %q", k, got[k], want[k])
					}
				}
				for _, k := range slices.Sorted(maps.Keys(got)) {
					if _, ok := want[k]; !ok {
						t.Errorf("key %s: got %q, want no row", k, got[k])
					}
				}
			}
		})
	}
}

func line(k int64, g int32, v sql.NullInt64, s sql.NullString) (string, string) {
	id := fmt.Sprintf("%d|%d", k, g)
	vs, ss := "null", "null"
	if v.Valid {
		vs = fmt.Sprint(v.Int64)
	}
	if s.Valid {
		ss = s.String
	}
	return id, id + "|" + vs + "|" + ss
}

func readSQL(db *sql.DB, table string) func(context.Context) (map[string]string, error) {
	return func(ctx context.Context) (map[string]string, error) {
		rows, err := db.QueryContext(ctx, "SELECT k, g, v, s FROM "+table)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		out := map[string]string{}
		for rows.Next() {
			var (
				k int64
				g int32
				v sql.NullInt64
				s sql.NullString
			)
			if err := rows.Scan(&k, &g, &v, &s); err != nil {
				return nil, err
			}
			id, l := line(k, g, v, s)
			out[id] = l
		}
		return out, rows.Err()
	}
}

func readPG(pool *pgxpool.Pool, table string) func(context.Context) (map[string]string, error) {
	return func(ctx context.Context) (map[string]string, error) {
		rows, err := pool.Query(ctx, "SELECT k, g, v, s FROM "+table)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var (
				k int64
				g int32
				v sql.NullInt64
				s sql.NullString
			)
			if err := rows.Scan(&k, &g, &v, &s); err != nil {
				return nil, err
			}
			id, l := line(k, g, v, s)
			out[id] = l
		}
		return out, rows.Err()
	}
}
