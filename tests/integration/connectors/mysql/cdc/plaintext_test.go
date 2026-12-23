//go:build integration

package cdc_test

import (
	"context"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// Under tls=preferred, the default, the driver reads a server without TLS in
// plaintext, and the replication client must do the same.
func TestMySQLChangeCaptureFromAServerWithoutTLS(t *testing.T) {
	db := testcontainers.SharedMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.RootDB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	var versions string
	if err := db.RootDB.QueryRowContext(ctx, "SELECT @@global.tls_version").Scan(&versions); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, statement := range []string{"SET GLOBAL tls_version = '" + versions + "'", "ALTER INSTANCE RELOAD TLS"} {
			if _, err := db.RootDB.Exec(statement); err != nil {
				t.Errorf("%s: %v", statement, err)
			}
		}
	})
	// An unusable TLS setup, reloaded without rollback, leaves the server without TLS.
	exec("SET GLOBAL tls_version = ''", "ALTER INSTANCE RELOAD TLS NO ROLLBACK ON ERROR", "CREATE TABLE test.plaintext (id bigint PRIMARY KEY)")

	src := mysqlsource.New()
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN + "&tls=preferred", "replication": "cdc", "server_id": 62600})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	first := &testutil.CollectSink{}
	defer first.Release()
	if err := src.ExtractChanges(ctx, first, filament.ChangeExtractOpts{Resources: []string{"plaintext"}}); err != nil {
		t.Fatal(err)
	}
	exec("INSERT INTO test.plaintext VALUES (1)")
	next := &testutil.CollectSink{}
	defer next.Release()
	checkpoints := map[string]filament.Checkpoint{"plaintext": testutil.StreamCheckpoint(t, first.Records, "plaintext")}
	if err := src.ExtractChanges(ctx, next, filament.ChangeExtractOpts{Resources: []string{"plaintext"}, Checkpoints: checkpoints}); err != nil {
		t.Fatal(err)
	}
	if got := len(testutil.DataRecords(next.Records)); got != 1 {
		t.Fatalf("read %d changes, want 1", got)
	}
}
