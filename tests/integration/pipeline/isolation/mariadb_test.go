//go:build integration

package isolation_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	mysqlsink "github.com/galaxy-io/filament/connectors/mysql/sink"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// A table the source user may not read and a table whose destination fails a
// CHECK each stop alone. MariaDB skips the rows a plain load breaks the CHECK
// with, and fails the statement of an upsert with an error number of its own.
func TestMariaDBRunIsolatesSourceAndSinkFailures(t *testing.T) {
	for _, version := range testcontainers.MariaDBVersions {
		for _, mode := range []filament.IngestionType{filament.IngestionFullReplace, filament.IngestionFullUpsert} {
			t.Run(fmt.Sprintf("%s %s", version.Name, mode), func(t *testing.T) {
				ctx := t.Context()
				db := testcontainers.SharedMariaDB(t, version)
				for _, stmt := range []string{
					"DROP DATABASE IF EXISTS iso_dst",
					"CREATE DATABASE iso_dst",
					"CREATE TABLE iso_dst.iso_b (id bigint NOT NULL, v varchar(16) NOT NULL, PRIMARY KEY (id), CHECK (id <= 100))",
					"CREATE OR REPLACE USER 'iso_reader'@'%' IDENTIFIED BY 'iso'",
				} {
					if _, err := db.RootDB.ExecContext(ctx, stmt); err != nil {
						t.Fatalf("%s: %v", stmt, err)
					}
				}
				tables := []string{"iso_a", "iso_b", "iso_c", "iso_d"}
				for _, table := range tables {
					stmts := []string{
						"CREATE TABLE " + db.Database + "." + table + " (id bigint PRIMARY KEY, v varchar(16) NOT NULL)",
						"INSERT INTO " + db.Database + "." + table + " SELECT seq, 'v' FROM " + db.Database + ".seq_1_to_500",
					}
					if table != "iso_d" {
						stmts = append(stmts, "GRANT SELECT ON "+db.Database+"."+table+" TO 'iso_reader'@'%'")
					}
					for _, stmt := range stmts {
						if _, err := db.RootDB.ExecContext(ctx, stmt); err != nil {
							t.Fatalf("%s: %v", stmt, err)
						}
					}
				}

				sources, sinks := registry.NewSources(), registry.NewSinks()
				sources.Register("mariadb", func() filament.Source { return mysqlsource.NewMariaDB() })
				sinks.Register("mariadb", func() filament.Sink { return mysqlsink.NewMariaDB() })
				readerDSN := strings.Replace(db.DSN, db.Username+":"+db.Password+"@", "iso_reader:iso@", 1)
				fact := testutil.RunToTerminal(t, ctx, sources, sinks, filament.RunSpec{
					Tenant: "t1", Run: "mariadb-iso",
					Source:         filament.Ref{Connector: "mariadb", Config: map[string]any{"dsn": readerDSN, "page_size": 50}},
					Sink:           filament.Ref{Connector: "mariadb", Config: map[string]any{"dsn": db.RootDSN, "database": "iso_dst"}},
					Resources:      tables,
					IngestionTypes: map[string]filament.IngestionType{"": mode},
					Options:        filament.RunOptions{IsolateResourceFailures: true, SnapshotParallelism: 1, BatchMaxRows: 50},
				})
				done, ok := fact.Data.(events.RunCompletedEvent)
				if !ok {
					t.Fatalf("terminal = %#v, want run.completed", fact.Data)
				}
				if want := []string{"iso_b", "iso_d"}; !slices.Equal(done.FailedResources, want) {
					t.Fatalf("failed resources = %v, want %v", done.FailedResources, want)
				}
				for _, table := range []string{"iso_a", "iso_c"} {
					var n int
					if err := db.RootDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM iso_dst."+table).Scan(&n); err != nil || n != 500 {
						t.Fatalf("%s: %d rows, err %v, want 500", table, n, err)
					}
				}
			})
		}
	}
}
