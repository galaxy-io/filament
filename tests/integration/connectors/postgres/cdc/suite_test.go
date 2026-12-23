//go:build integration

package cdc_test

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/tests/integration/cdcsuite"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

// postgresAdapter runs the shared CDC suite against the Postgres source.
type postgresAdapter struct {
	dsn  string
	pool *pgxpool.Pool
	// pages is the window size in heap blocks.
	pages  int
	layout layout
}

// layout is how a suite table is stored and identified. Its statements
// name the table {table}, quoted, and {name}, bare.
type layout struct {
	name string
	// id is the id column's type, bigint when empty, and idOf the expression
	// that makes one from a bigint.
	id, idOf string
	create   string
	after    []string
	// value is the starting value of row g.
	value string
	// async commits without waiting for WAL to be written.
	async bool
	// pages is the matrix's window size, 100 when zero, for a layout whose
	// pages do not hold about 30 rows.
	pages int
}

const plainTable = `CREATE TABLE {table} (id bigint PRIMARY KEY, value text NOT NULL, note text NOT NULL DEFAULT '')`

// layouts are the tables the matrix covers.
var layouts = []layout{
	{name: "full", create: plainTable, after: []string{`ALTER TABLE {table} REPLICA IDENTITY FULL`}},
	{name: "default", create: plainTable},
	// A commit is visible before its WAL is written, let alone decoded.
	{name: "async", create: plainTable, async: true},
	{name: "index", create: plainTable, after: []string{
		`CREATE UNIQUE INDEX {name}_identity ON {table} (id, note)`,
		`ALTER TABLE {table} REPLICA IDENTITY USING INDEX {name}_identity`,
	}},
	// Updates stay in their page, inside the window that holds the old row.
	{name: "hot", create: plainTable + ` WITH (fillfactor = 50)`, pages: 200},
	// Values stored out of line, which an update that leaves them alone does
	// not log.
	{name: "toast", create: plainTable + ` WITH (fillfactor = 80)`, value: `CASE WHEN g % 4 = 0 THEN (SELECT string_agg(md5(g::text || i), '') FROM generate_series(1, 90) i) ELSE rpad('old', 200, 'x') END`, after: []string{
		`ALTER TABLE {table} REPLICA IDENTITY FULL`, `ALTER TABLE {table} ALTER COLUMN value SET STORAGE EXTERNAL`,
	}},
	{name: "composite", create: `CREATE TABLE {table} (region int NOT NULL DEFAULT 3, id bigint NOT NULL, value text NOT NULL, note text NOT NULL DEFAULT '', PRIMARY KEY (region, id))`},
	{name: "text", id: "text", idOf: "lpad((%s)::text, 12, '0')", create: `CREATE TABLE {table} (id text PRIMARY KEY, value text NOT NULL, note text NOT NULL DEFAULT '')`},
	// A changed key moves its row to the last partition.
	{name: "range", create: plainTable + ` PARTITION BY RANGE (id)`, after: []string{
		`CREATE TABLE {name}_p1 PARTITION OF {table} FOR VALUES FROM (0) TO (6000)`,
		`CREATE TABLE {name}_p2 PARTITION OF {table} FOR VALUES FROM (6000) TO (20000)`,
		`CREATE TABLE {name}_p3 PARTITION OF {table} DEFAULT`,
	}},
	{name: "hash", create: plainTable + ` PARTITION BY HASH (id)`, after: []string{
		`CREATE TABLE {name}_p1 PARTITION OF {table} FOR VALUES WITH (MODULUS 2, REMAINDER 0)`,
		`CREATE TABLE {name}_p2 PARTITION OF {table} FOR VALUES WITH (MODULUS 2, REMAINDER 1)`,
	}},
}

var (
	_ cdcsuite.Adapter  = postgresAdapter{}
	_ cdcsuite.Rewriter = postgresAdapter{}
	_ cdcsuite.Evolver  = postgresAdapter{}
	_ cdcsuite.Staller  = postgresAdapter{}
)

// Postgres lands rows older than a window's anchor without merge, so a window
// under churn owes the rest to merge.

func TestPostgresContinuousCDCSuite(t *testing.T) {
	cdcsuite.Run(t, newPostgresAdapter(t, 4, layouts[0]), cdcsuite.Options{Rows: 600, ExpectOwed: true})
}

func newPostgresAdapter(t *testing.T, pages int, l layout) postgresAdapter {
	t.Helper()
	pg := testcontainers.SharedPostgresCDC(t)
	config, err := pgxpool.ParseConfig(pg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	// Cells hold transactions open.
	config.MaxConns = 70
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return postgresAdapter{dsn: pg.DSN(), pool: pool, pages: pages, layout: l}
}

func (a postgresAdapter) NewSource(t *testing.T, ctx context.Context) filament.StreamSource {
	t.Helper()
	dsn, err := url.Parse(a.dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	// Not far above the interval the source reports at, so a stream that
	// stops reporting while it reads a window or commits loses its connection.
	query.Set("options", "-c wal_sender_timeout=20s")
	dsn.RawQuery = query.Encode()
	src := pgsource.New()
	// One pool connection must suffice while a window snapshot holds one.
	if err := src.Configure(ctx, filament.NewConfig(map[string]any{"dsn": dsn.String(), "replication": "cdc", "max_conns": 1, "shard_pages": a.pages})); err != nil {
		t.Fatal(err)
	}
	return src
}

// CreateTable fills about 30 rows to a heap page.
func (a postgresAdapter) CreateTable(ctx context.Context, table string, rows int) error {
	ident := pgx.Identifier{table}.Sanitize()
	statements := append([]string{a.layout.create}, a.layout.after...)
	value := `rpad('old', 200, 'x')`
	if a.layout.value != "" {
		value = a.layout.value
	}
	statements = append(statements, fmt.Sprintf("INSERT INTO {table} (id, value) SELECT %s, %s FROM generate_series(0, %d) g ORDER BY g", a.key("g"), value, rows-1))
	names := strings.NewReplacer("{table}", ident, "{name}", table)
	for _, statement := range statements {
		if _, err := a.pool.Exec(ctx, names.Replace(statement)); err != nil {
			return fmt.Errorf("%s: %w", statement, err)
		}
	}
	return nil
}

// key is the id a bigint expression names.
func (a postgresAdapter) key(expression string) string {
	if a.layout.idOf == "" {
		return expression
	}
	return fmt.Sprintf(a.layout.idOf, expression)
}

func (a postgresAdapter) Begin(ctx context.Context) (cdcsuite.Tx, error) {
	tx, err := a.pool.Begin(ctx)
	if err == nil && a.layout.async {
		_, err = tx.Exec(ctx, "SET LOCAL synchronous_commit = off")
	}
	return postgresTx{a, tx}, err
}

type postgresTx struct {
	a  postgresAdapter
	tx pgx.Tx
}

func (t postgresTx) Apply(ctx context.Context, table string, op cdcsuite.Op) error {
	ident, id, to := pgx.Identifier{table}.Sanitize(), t.a.key("$1::bigint"), t.a.key("$2::bigint")
	sql, args := "", []any{op.ID}
	switch op.Kind {
	case cdcsuite.Savepoint:
		_, err := t.tx.Exec(ctx, "SAVEPOINT s")
		return err
	case cdcsuite.Undo:
		_, err := t.tx.Exec(ctx, "ROLLBACK TO SAVEPOINT s")
		return err
	case cdcsuite.Insert:
		sql, args = "INSERT INTO "+ident+" (id, value) VALUES ("+id+", $2)", append(args, op.Value)
	case cdcsuite.Update:
		sql, args = "UPDATE "+ident+" SET value = $2 WHERE id = "+id, append(args, op.Value)
	case cdcsuite.Touch:
		sql, args = "UPDATE "+ident+" SET note = $2 WHERE id = "+id, append(args, op.Value)
	case cdcsuite.Delete:
		sql = "DELETE FROM " + ident + " WHERE id = " + id
	case cdcsuite.Rekey:
		sql, args = "UPDATE "+ident+" SET id = "+to+" WHERE id = "+id, append(args, op.To)
	default:
		return fmt.Errorf("unknown statement %q", op.Kind)
	}
	tag, err := t.tx.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() != 1 {
		err = fmt.Errorf("%d rows affected", tag.RowsAffected())
	}
	return err
}

func (t postgresTx) End(ctx context.Context, commit bool) error {
	if commit {
		return t.tx.Commit(ctx)
	}
	return t.tx.Rollback(ctx)
}

func (a postgresAdapter) Rows(ctx context.Context, table string) (map[string]string, error) {
	rows, err := a.pool.Query(ctx, "SELECT id::text, value FROM "+pgx.Identifier{table}.Sanitize())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var id, value string
		if err := rows.Scan(&id, &value); err != nil {
			return nil, err
		}
		got[id] = value
	}
	return got, rows.Err()
}

// Rewrite moves every row to a new filenode.
func (a postgresAdapter) Rewrite(ctx context.Context, table string) error {
	_, err := a.pool.Exec(ctx, "VACUUM FULL "+pgx.Identifier{table}.Sanitize())
	return err
}

// AddColumn leaves WAL written before it without the column.
func (a postgresAdapter) AddColumn(ctx context.Context, table string) error {
	_, err := a.pool.Exec(ctx, "ALTER TABLE "+pgx.Identifier{table}.Sanitize()+" ADD COLUMN extra int DEFAULT 7")
	return err
}

// Stall makes commits wait for a synchronous standby that does not exist. They
// are in WAL by then, and in no snapshot until the wait ends.
func (a postgresAdapter) Stall(ctx context.Context) (func() error, error) {
	set := func(ctx context.Context, sql string) error {
		for _, statement := range []string{sql, "SELECT pg_reload_conf()"} {
			if _, err := a.pool.Exec(ctx, statement); err != nil {
				return err
			}
		}
		// The server applies a reload in its own time.
		time.Sleep(300 * time.Millisecond)
		return nil
	}
	return func() error {
		return set(context.WithoutCancel(ctx), "ALTER SYSTEM RESET synchronous_standby_names")
	}, set(ctx, "ALTER SYSTEM SET synchronous_standby_names = 'nobody'")
}

func (postgresAdapter) BaselineCodec() string { return pgsource.BaselineCodec }

// Cleanup drops the stream's tables and slot, which the shared server must not
// run out of.
func (a postgresAdapter) Cleanup(ctx context.Context, table string) {
	// The server holds the slot for a moment after the stream disconnects.
	for range 100 {
		_, _ = a.pool.Exec(ctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE slot_name = $1 AND NOT active", "filament_"+table)
		var held bool
		if err := a.pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_replication_slots WHERE slot_name = $1)", "filament_"+table).Scan(&held); err != nil || !held {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, _ = a.pool.Exec(ctx, "DROP PUBLICATION IF EXISTS "+pgx.Identifier{"filament_" + table}.Sanitize())
	for _, suffix := range []string{"", "_b", "_c"} {
		_, _ = a.pool.Exec(ctx, "DROP TABLE IF EXISTS "+pgx.Identifier{table + suffix}.Sanitize())
	}
}
