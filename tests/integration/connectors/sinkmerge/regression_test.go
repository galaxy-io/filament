//go:build integration

package sinkmerge_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

// mergeBatches runs one sink session that applies each batch of rows under
// CDC merge.
func mergeBatches(t *testing.T, s filament.Sink, config map[string]any, schema rowmodel.Schema, batches [][][]any, ops [][]rowmodel.Operation) error {
	t.Helper()
	ctx := context.Background()
	policy := filament.WritePolicyForIngestion(filament.IngestionCDCMerge)
	policy.Keys = schema.PrimaryKey
	run := filament.RunSpec{
		Run:           "merge-regression",
		Sink:          filament.Ref{Connector: s.Name(), Config: config},
		WritePolicies: map[string]filament.WritePolicy{schema.Resource: policy},
	}
	if err := s.Open(ctx, run); err != nil {
		return err
	}
	defer func() { _ = s.Close(ctx) }()
	if err := s.(filament.Schematized).EnsureSchema(ctx, schema.Resource, schema); err != nil {
		return err
	}
	if err := s.Begin(ctx); err != nil {
		return err
	}
	for i := range batches {
		b := testutil.BuildBatch(schema.Resource, schema, batches[i], ops[i])
		b.Seq = uint64(i) //nolint:gosec // small index
		_, err := s.Apply(ctx, b, filament.ApplyOptions{Policy: policy})
		b.Release()
		if err != nil {
			return err
		}
	}
	return s.Commit(ctx)
}

func keys(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// A case-sensitive text key folds as the table compares it, even when the
// database's default collation ignores case.
func TestMySQLMergeKeepsTheKeyCollation(t *testing.T) {
	my := testcontainers.SharedMySQL(t)
	for _, ddl := range []string{
		"CREATE DATABASE IF NOT EXISTS landing",
		"CREATE TABLE landing.cased (k varchar(10) COLLATE utf8mb4_bin NOT NULL, v bigint NULL, PRIMARY KEY (k)) DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin",
	} {
		if _, err := my.DB.ExecContext(context.Background(), ddl); err != nil {
			t.Fatal(err)
		}
	}
	var dflt string
	if err := my.DB.QueryRowContext(context.Background(), "SELECT DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = 'landing'").Scan(&dflt); err != nil {
		t.Fatal(err)
	}
	if dflt == "utf8mb4_bin" {
		t.Fatalf("the database default collation must differ from the table's to test this, got %s", dflt)
	}
	schema := rowmodel.Schema{Resource: "cased", PrimaryKey: []string{"k"}, Fields: []rowmodel.Field{
		{Name: "k", Logical: rowmodel.LogicalString}, {Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
	}}
	ins, del := rowmodel.OpInsert, rowmodel.OpDelete
	err := mergeBatches(t, mysqlsink.New(), map[string]any{"dsn": my.DSN, "database": "landing"}, schema,
		[][][]any{{{"A", int64(1)}, {"a", int64(2)}, {"B", int64(3)}}, {{"b", int64(4)}, {"B", nil}}},
		[][]rowmodel.Operation{{ins, ins, ins}, {ins, del}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := keys(t, my.DB, "SELECT k FROM landing.cased ORDER BY k"), []string{"A", "a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("keys %v, want %v", got, want)
	}
}

// A MariaDB compressed or uuid key folds through the temp table, which repeats
// the destination's declaration, and a case-sensitive text key stays one.
func TestMariaDBMergeKeepsItsColumnDeclarations(t *testing.T) {
	for _, version := range testcontainers.MariaDBVersions {
		t.Run(version.Name, func(t *testing.T) {
			maria := testcontainers.SharedMariaDB(t, version)
			schema := rowmodel.Schema{Resource: "declared", Engine: "mariadb", PrimaryKey: []string{"id", "k"}, Fields: []rowmodel.Field{
				{Name: "id", Logical: rowmodel.LogicalUUID, Native: "uuid"},
				{Name: "k", Logical: rowmodel.LogicalString, Native: "varchar(10)"},
				{Name: "note", Logical: rowmodel.LogicalString, Native: "varchar(200) /*M!100301 COMPRESSED*/", Nullable: true},
				{Name: "host", Logical: rowmodel.LogicalString, Native: "inet6", Nullable: true},
			}}
			for _, ddl := range []string{
				"CREATE DATABASE IF NOT EXISTS landing",
				"CREATE TABLE landing.declared (id uuid NOT NULL, k varchar(10) NOT NULL, note varchar(200) COMPRESSED NULL, host inet6 NULL, PRIMARY KEY (id, k)) DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin",
			} {
				if _, err := maria.DB.ExecContext(context.Background(), ddl); err != nil {
					t.Fatal(err)
				}
			}
			const id = "123e4567-e89b-12d3-a456-426614174000"
			ins, del := rowmodel.OpInsert, rowmodel.OpDelete
			err := mergeBatches(t, mysqlsink.NewMariaDB(), map[string]any{"dsn": maria.DSN, "database": "landing"}, schema,
				[][][]any{{{id, "A", "one", "::1"}, {id, "a", "two", nil}, {id, "B", nil, nil}}, {{id, "b", "four", "2001:db8::2"}, {id, "B", nil, nil}}},
				[][]rowmodel.Operation{{ins, ins, ins}, {ins, del}})
			if err != nil {
				t.Fatal(err)
			}
			got := keys(t, maria.DB, "SELECT CONCAT_WS(' ', k, note, host) FROM landing.declared ORDER BY k")
			if want := []string{"A one ::1", "a two", "b four 2001:db8::2"}; !slices.Equal(got, want) {
				t.Fatalf("rows %q, want %q", got, want)
			}
		})
	}
}

// A batch that deletes a row and inserts another with the deleted row's value
// of a unique non-key column applies, as it would in order.
func TestPostgresMergeDeletesBeforeItInserts(t *testing.T) {
	pg := testcontainers.Postgres(t)
	ctx := context.Background()
	for _, ddl := range []string{
		"CREATE SCHEMA landing",
		"CREATE TABLE landing.people (id bigint PRIMARY KEY, email text UNIQUE)",
		"INSERT INTO landing.people VALUES (1, 'a')",
	} {
		if _, err := pg.Pool().Exec(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	schema := rowmodel.Schema{Resource: "people", PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "email", Logical: rowmodel.LogicalString, Nullable: true},
	}}
	err := mergeBatches(t, pgsink.New(), map[string]any{"dsn": pg.DSN(), "schema": "landing"}, schema,
		[][][]any{{{int64(1), nil}, {int64(2), "a"}}},
		[][]rowmodel.Operation{{rowmodel.OpDelete, rowmodel.OpInsert}})
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	var email string
	if err := pg.Pool().QueryRow(ctx, "SELECT id, email FROM landing.people").Scan(&id, &email); err != nil {
		t.Fatal(err)
	}
	if id != 2 || email != "a" {
		t.Fatalf("row (%d, %s), want (2, a)", id, email)
	}
}
