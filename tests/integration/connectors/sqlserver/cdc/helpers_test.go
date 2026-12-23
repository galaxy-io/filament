//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	source "github.com/galaxy-io/filament/connectors/sqlserver/source"
	"github.com/galaxy-io/filament/streamkit"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

type collector struct {
	testutil.CollectSink
	controls []filament.Control
}

func (c *collector) Control(_ context.Context, control filament.Control) error {
	c.controls = append(c.controls, control)
	return nil
}

// exec runs statements on db and fails the test on the first error.
func exec(t *testing.T, ctx context.Context, db *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// newSource configures a CDC source on ms with config added.
func newSource(t *testing.T, ctx context.Context, dsn string, config map[string]any) *source.Source {
	t.Helper()
	cfg := map[string]any{"connection_method": "url", "dsn": dsn, "replication": "cdc", "manage_capture": false}
	maps.Copy(cfg, config)
	src := source.New()
	if err := src.Configure(ctx, filament.NewConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Teardown(context.Background()) })
	return src
}

// streamOpts opens a stream of tables that joins as pending members.
func streamOpts(stream string, tables ...string) filament.StreamOpenOpts {
	membership := map[string]filament.ReplicationStreamResourceStatus{}
	for _, table := range tables {
		membership[table] = filament.ReplicationStreamResourcePending
	}
	return filament.StreamOpenOpts{
		Resources:  tables,
		Membership: membership,
		Attempt:    filament.AttemptRef{RunID: "run", ExecutionID: "execution", StreamID: stream, Generation: 1, Token: 1}, MembershipRevision: 1,
		CheckAuthority:     func(context.Context) error { return nil },
		CommittedPositions: filament.DomainPositions{},
	}
}

// enableCapture gives table a capture instance and waits until capture has
// set where it begins.
func enableCapture(t *testing.T, ctx context.Context, db *sql.DB, table string) {
	t.Helper()
	exec(t, ctx, db, fmt.Sprintf("EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'%s', @role_name = NULL", table))
	if err := awaitInstance(ctx, db, table); err != nil {
		t.Fatal(err)
	}
}

// seedTable creates table with rows rows of 100 bytes, captured.
func seedTable(t *testing.T, ctx context.Context, db *sql.DB, table string, rows int) {
	t.Helper()
	exec(t, ctx, db,
		fmt.Sprintf("CREATE TABLE dbo.%s (id bigint PRIMARY KEY, v varchar(200) NOT NULL)", table),
		fmt.Sprintf(`WITH n AS (SELECT TOP (%d) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns a CROSS JOIN sys.all_columns b)
INSERT INTO dbo.%s SELECT n, REPLICATE('x', 100) FROM n`, rows, table))
	enableCapture(t, ctx, db, table)
}

// readEpoch reads one boundary and certifies what it covers.
func readEpoch(t *testing.T, ctx context.Context, session filament.StreamSession, out *collector) filament.Coverage {
	t.Helper()
	coverage, err := session.Read(ctx, out, filament.Boundary{MaxRecords: 5000, MaxWait: 200 * time.Millisecond, MaxAge: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if len(coverage.Positions) == 0 {
		return coverage
	}
	if err := session.Acknowledge(ctx, coverage); err != nil {
		t.Fatal(err)
	}
	return coverage
}

// readBaseline reads and certifies epochs into positions until a table is
// activated.
func readBaseline(t *testing.T, ctx context.Context, session filament.StreamSession, out *collector, positions filament.DomainPositions) {
	t.Helper()
	for epochs := 0; ; epochs++ {
		if epochs > 500 {
			t.Fatal("the baseline never finished")
		}
		coverage := readEpoch(t, ctx, session, out)
		maps.Copy(positions, coverage.Positions)
		if len(coverage.Activated) > 0 {
			return
		}
	}
}

// baselineCursor is the baseline cursor among positions, if any.
func baselineCursor(t *testing.T, positions filament.DomainPositions) (streamkit.BaselineCursor, bool) {
	t.Helper()
	for _, p := range positions {
		if p.Codec != source.BaselineCodec {
			continue
		}
		cursor, err := streamkit.ParseBaselineCursor(p.Codec, p)
		if err != nil {
			t.Fatal(err)
		}
		return cursor, true
	}
	return streamkit.BaselineCursor{}, false
}

// txnTimeout bounds one transaction of a fixture's writer.
const txnTimeout = 30 * time.Second

// writeSteadily changes, deletes and inserts rows across the table in small
// transactions until stopped.
func writeSteadily(t *testing.T, ctx context.Context, db *sql.DB, table string, rows int) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	n := 0
	wg.Go(func() {
		for i := 0; ctx.Err() == nil; i++ {
			if err := writeOnce(ctx, db, table, rows, i); err != nil {
				t.Errorf("writer: %v", err)
				return
			}
			n++
			time.Sleep(2 * time.Millisecond)
		}
	})
	// Stopping twice is safe, so a test defers it as well as stopping when it
	// needs the writes done.
	return sync.OnceFunc(func() { cancel(); wg.Wait(); t.Logf("writer: %d transactions", n) })
}

// writeOnce commits one of writeSteadily's transactions. Stopping the writer
// lets the transaction finish, so it runs under a deadline of its own.
func writeOnce(ctx context.Context, db *sql.DB, table string, rows, i int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), txnTimeout)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE dbo." + table + " SET v = @p1 WHERE id = @p2", []any{"u" + strconv.Itoa(i), (i*7919)%rows + 1}},
		{"DELETE FROM dbo." + table + " WHERE id = @p1", []any{(i*104729)%rows + 1}},
		{"INSERT INTO dbo." + table + " VALUES (@p1, 'new')", []any{1000000 + i}},
	} {
		if _, err := tx.ExecContext(ctx, s.sql, s.args...); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// awaitSource reads until the destination holds what the source holds, once
// the source stops changing. It compares the rows after every read it allows.
func awaitSource(t *testing.T, ctx context.Context, db *sql.DB, table string, session filament.StreamSession, out *collector) {
	t.Helper()
	want := sourceRows(t, ctx, db, table)
	for reads := 0; ; reads++ {
		got := appliedRows(t, out, table)
		if maps.Equal(got, want) {
			return
		}
		if reads == 100 {
			t.Fatalf("destination differs from the source: %s", rowsDiff(got, want))
		}
		readEpoch(t, ctx, session, out)
	}
}

// sourceRows is each row's v by id.
func sourceRows(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT CAST(id AS varchar(40)), v FROM dbo."+table)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]string{}
	for rows.Next() {
		var id, v string
		if err := rows.Scan(&id, &v); err != nil {
			t.Fatal(err)
		}
		got[id] = v
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// appliedRows replays what the stream sent for table, each row's v by id: a
// baseline row lands, a log row lands or leaves.
func appliedRows(t *testing.T, out *collector, table string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, batch := range out.BatchesFor(table) {
		if batch.Drained || batch.Control != nil {
			continue
		}
		rows := batch.Rows()
		id, v := rows.Schema().FieldIndices("id"), rows.Schema().FieldIndices("v")
		if len(id) != 1 || len(v) != 1 {
			t.Fatalf("a batch of %s lacks id or v: %s", table, rows.Schema())
		}
		for i := range int(rows.NumRows()) {
			key := rows.Column(id[0]).ValueStr(i)
			if batch.Op(i) == filament.OpDelete {
				delete(got, key)
				continue
			}
			got[key] = rows.Column(v[0]).ValueStr(i)
		}
	}
	return got
}

// columnValue is the last value out holds of a row's column.
func columnValue(t *testing.T, out *collector, table, id, column string) string {
	t.Helper()
	var value string
	for _, batch := range out.BatchesFor(table) {
		if batch.Drained || batch.Control != nil {
			continue
		}
		rows := batch.Rows()
		ids, cols := rows.Schema().FieldIndices("id"), rows.Schema().FieldIndices(column)
		if len(ids) != 1 || len(cols) != 1 {
			continue
		}
		for i := range int(rows.NumRows()) {
			if rows.Column(ids[0]).ValueStr(i) == id {
				value = rows.Column(cols[0]).ValueStr(i)
			}
		}
	}
	return value
}

// rowsDiff counts the rows got lacks, holds without want, and holds with
// another value.
func rowsDiff(got, want map[string]string) string {
	missing, extra, stale := 0, 0, 0
	for id, v := range want {
		g, ok := got[id]
		switch {
		case !ok:
			missing++
		case g != v:
			stale++
		}
	}
	for id := range got {
		if _, ok := want[id]; !ok {
			extra++
		}
	}
	return fmt.Sprintf("%d missing, %d extra, %d stale", missing, extra, stale)
}

// loginDSN is ms's DSN signed in as another login.
func loginDSN(t *testing.T, ms *testcontainers.MSSQL, login, password string) string {
	t.Helper()
	u, err := url.Parse(ms.DSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(login, password)
	return u.String()
}
