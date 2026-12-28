//go:build integration

package mariadb_test

import (
	"context"
	"slices"
	"testing"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A source of another engine picks portable types, but a table that already
// exists keeps its own, and MariaDB's uuid and inet columns refuse the binary
// text a load sends unless it is converted.
func TestMariaDBLoadsPortableTypesIntoNativeColumns(t *testing.T) {
	const (
		first  = "123e4567-e89b-12d3-a456-426614174000"
		second = "123e4567-e89b-12d3-a456-426614174001"
	)
	fields := []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "tag", Logical: rowmodel.LogicalUUID},
		{Name: "v4", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "v6", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "doc", Logical: rowmodel.LogicalString, Nullable: true},
	}
	rows := [][]any{{int64(1), first, "192.168.1.10", "2001:db8::1", `{"a":1}`}, {int64(2), second, nil, nil, nil}}
	want := []string{"1|" + first + "|192.168.1.10|2001:db8::1|{\"a\":1}", "2|" + second + "|<null>|<null>|<null>"}

	forEachVersion(t, func(ctx context.Context, t *testing.T, db *testcontainers.MariaDB) {
		exec(ctx, t, db.RootDB, "CREATE DATABASE native")
		for _, tc := range []struct {
			name      string
			ingestion filament.IngestionType
			key       string
		}{
			{"replaced", filament.IngestionFullReplace, "id"},
			{"appended", filament.IngestionFullAppend, ""},
			{"upserted", filament.IngestionFullUpsert, "id"},
			// An integer key loads into the table directly, any other through the
			// merge's temporary table.
			{"merged", filament.IngestionCDCMerge, "id"},
			{"folded", filament.IngestionCDCMerge, "tag"},
		} {
			schema := rowmodel.Schema{Resource: tc.name, Engine: "postgres", Fields: fields}
			key := ""
			if tc.key != "" {
				schema.PrimaryKey = []string{tc.key}
				key = ", PRIMARY KEY (" + tc.key + ")"
			}
			exec(ctx, t, db.RootDB, "CREATE TABLE native."+tc.name+" (id bigint NOT NULL, tag uuid NOT NULL, v4 inet4 NULL, v6 inet6 NULL, doc json NULL"+key+")")

			policy := filament.WritePolicyForIngestion(tc.ingestion)
			policy.Resource, policy.Keys = tc.name, schema.PrimaryKey
			sink := mysqlsink.NewMariaDB()
			if err := sink.Open(ctx, filament.RunSpec{
				Run: "native", Resources: []string{tc.name},
				Sink:          filament.Ref{Config: map[string]any{"dsn": db.RootDSN, "database": "native"}},
				WritePolicies: map[string]filament.WritePolicy{tc.name: policy},
			}); err != nil {
				t.Fatal(err)
			}
			batch := testutil.BuildBatch(tc.name, schema, rows, []rowmodel.Operation{rowmodel.OpInsert, rowmodel.OpInsert})
			err := sink.EnsureSchema(ctx, tc.name, schema)
			if err == nil {
				_, err = sink.Apply(ctx, batch, filament.ApplyOptions{Policy: policy})
			}
			batch.Release()
			_ = sink.Close(ctx)
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
				continue
			}
			if got := lines(ctx, t, db.RootDB, "SELECT id, tag, v4, v6, doc FROM native."+tc.name+" ORDER BY id"); !slices.Equal(got, want) {
				t.Errorf("%s rows = %q, want %q", tc.name, got, want)
			}
		}
	})
}
