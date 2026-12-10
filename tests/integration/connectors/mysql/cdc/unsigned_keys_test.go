//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	mysqlsource "github.com/galaxy-io/filament/connectors/mysql/source"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// Unsigned keys above the signed range of their width order after every key
// below it. A table keyed by each width reads in windows while the binlog
// changes its highest keys, and ends equal to its source.
func TestMySQLContinuousUnsignedKeys(t *testing.T) {
	db := testcontainers.MySQLContainer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	widths := []struct {
		typ string
		max uint64
	}{
		{"tinyint", 1<<8 - 1},
		{"smallint", 1<<16 - 1},
		{"mediumint", 1<<24 - 1},
		{"int", 1<<32 - 1},
	}
	exec := func(statements ...string) {
		t.Helper()
		for _, statement := range statements {
			if _, err := db.DB.ExecContext(ctx, statement); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
	}
	// key is the k-th 250th of the width's range, distinct for every width.
	key := func(max uint64, k int) uint64 { return max * uint64(k) / 250 }
	var tables []string
	for _, w := range widths {
		table := "unsigned_" + w.typ
		tables = append(tables, table)
		exec(fmt.Sprintf("CREATE TABLE %s (id %s unsigned PRIMARY KEY, v varchar(20) NOT NULL)", table, w.typ))
		for k := 1; k < 250; k++ {
			exec(fmt.Sprintf("INSERT INTO %s VALUES (%d, 'seed')", table, key(w.max, k)))
		}
	}
	src := mysqlsource.New()
	// Windows of a hundred rows, so each table reads in three.
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": db.DSN, "replication": "cdc", "page_size": 1, "server_id": 62450})); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = src.Teardown(context.Background()) }()
	membership := map[string]filament.ReplicationStreamResourceStatus{}
	for _, table := range tables {
		membership[table] = filament.ReplicationStreamResourcePending
	}
	session, err := src.OpenStream(ctx, filament.StreamOpenOpts{
		Resources: tables, Membership: membership, MembershipRevision: 1,
		Attempt:        filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: "unsigned", Generation: 1, Token: 1},
		CheckAuthority: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	// Change the highest keys of every table while the baselines read.
	for epochs, active := 0, 0; active < len(tables); epochs++ {
		if epochs > 2000 {
			t.Fatalf("%d of %d baselines finished", active, len(tables))
		}
		if epochs < 30 {
			for _, w := range widths {
				table := "unsigned_" + w.typ
				exec(fmt.Sprintf("UPDATE %s SET v = 'u%d' WHERE id = %d", table, epochs, key(w.max, 249)),
					fmt.Sprintf("DELETE FROM %s WHERE id = %d", table, key(w.max, 248-epochs)),
					fmt.Sprintf("INSERT INTO %s VALUES (%d, 'new') ON DUPLICATE KEY UPDATE v = 'again%d'", table, w.max-uint64(epochs), epochs))
			}
		}
		coverage := readEpoch(t, ctx, session, out)
		active += len(coverage.Activated)
	}
	for _, table := range tables {
		awaitSource(t, ctx, db.DB, table, session, out)
	}
}
