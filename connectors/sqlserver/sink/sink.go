// Package sqlserver writes typed tables to Microsoft SQL Server and Azure SQL
// through the TDS bulk load protocol (INSERT BULK), the path bcp and
// SqlBulkCopy use.
package sqlserver

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/sqlserver/internal/connection"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
)

const defaultSchema = "dbo"

// Sink loads each resource into its own typed table. EnsureSchema creates the
// table before extraction. Append and replace batches bulk load straight into
// the table, one INSERT BULK statement per batch, so a batch lands whole or not
// at all. Upsert and merge batches bulk load into a session temp table and fold
// into the destination by key in one transaction, the last operation per key
// winning.
type Sink struct {
	sinkstate.SingleWrite
	profile   connection.Profile
	db        *sql.DB
	database  string
	schema    string
	tableLock bool
	policies  map[string]filament.WritePolicy
	written   atomic.Int64

	// tables is populated entirely during the engine's pre-extract EnsureSchema
	// pass (sequential), then only read by concurrent Apply calls.
	tables map[string]*table
}

// table is one resource's ensured destination.
type table struct {
	qualified string
	objectID  int64 // the table's object_id, which tells two names for one table apart
	fields    []rowmodel.Field
	names     []string // unquoted column names, schema order, for INSERT BULK
	// liveNames spells each column as the destination table does, which the
	// direct load names. A case-insensitive catalog may differ from names.
	liveNames []string
	// stageNames names the temp table's columns for the staged load, by
	// position, then its bookkeeping columns.
	stageNames []string
	input      *arrow.Schema
	resumable  bool

	// The keyed fold: key positions and how each compares, the temp table
	// DDL, the statement that collapses repeated keys in it, and the
	// statements that fold it into the destination. Empty for a keyless
	// table. hashKeys is set when every key column has the type this sink
	// creates, so repeatedKeys can skip the collapse for a batch without
	// repeats.
	keyIdx                                      []int
	keyKinds                                    []keyKind
	hashKeys                                    bool
	stageDDL, dedupeSQL, foldSQL, foldDeleteSQL string
	// fold serializes keyed folds into this table. Concurrent folds block one
	// another on row and table locks and can deadlock. Measured, one at a time
	// is faster.
	fold sync.Mutex
}

// New returns an unconfigured SQL Server sink.
func New() *Sink { return &Sink{profile: connection.SQLServer} }

// NewAzureSQL returns an unconfigured Azure SQL sink.
func NewAzureSQL() *Sink { return &Sink{profile: connection.AzureSQL} }

var (
	_ filament.Sink              = (*Sink)(nil)
	_ filament.ConfigValidatable = (*Sink)(nil)
	_ filament.LiveValidatable   = (*Sink)(nil)
	_ filament.Schematized       = (*Sink)(nil)
)

// Name identifies this sink implementation.
func (t *Sink) Name() string {
	if t.profile == connection.AzureSQL {
		return "azuresql"
	}
	return "sqlserver"
}

func (t *Sink) errorf(format string, args ...any) error {
	return fmt.Errorf(t.Name()+" sink: "+format, args...)
}

// Validate checks connection syntax without opening a network connection.
func (t *Sink) Validate(cfg filament.Config) error {
	if _, err := t.profile.Resolve(cfg); err != nil {
		return t.errorf("connection config: %w", err)
	}
	if s := schemaName(cfg); !validIdentifier(s) {
		return t.errorf("invalid schema %q", s)
	}
	return nil
}

// TestConnection opens, pings and closes a short-lived pool.
func (t *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	resolved, err := t.profile.Resolve(cfg)
	if err != nil {
		return t.errorf("connection config: %w", err)
	}
	if err := connection.Test(ctx, resolved); err != nil {
		return t.errorf("%w", err)
	}
	return nil
}

func schemaName(cfg filament.Config) string {
	if s := cfg.String("schema"); s != "" {
		return s
	}
	return defaultSchema
}

// Open resolves the connection, opens a pool sized for the run's write
// parallelism and creates the destination schema when it is missing. Tables are
// created per resource by EnsureSchema.
func (t *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	cfg := filament.NewConfig(run.Sink.Config)
	resolved, err := t.profile.Resolve(cfg)
	if err != nil {
		return t.errorf("connection config: %w", err)
	}
	t.schema = schemaName(cfg)
	if !validIdentifier(t.schema) {
		return t.errorf("invalid schema %q", t.schema)
	}
	t.database = resolved.Database
	t.tableLock = cfg.Bool("table_lock")
	t.policies = run.WritePolicies
	t.written.Store(0)
	t.tables = map[string]*table{}

	db, err := connection.Open(resolved)
	if err != nil {
		return t.errorf("open: %w", err)
	}
	// Every Apply holds a connection for a whole bulk load. Keep that many
	// idle too: the pool's default of two would close and reopen connections,
	// login and TLS handshake included, between batches.
	conns := 8
	if n := run.Options.SnapshotParallelism; n > 0 {
		conns = max(n, 4)
	}
	db.SetMaxOpenConns(conns)
	db.SetMaxIdleConns(conns)
	const ensureSchema = `IF SCHEMA_ID(@p1) IS NULL BEGIN DECLARE @ddl nvarchar(max) = N'CREATE SCHEMA ' + QUOTENAME(@p1); EXEC(@ddl) END`
	if _, err := db.ExecContext(ctx, ensureSchema, t.schema); err != nil {
		_ = db.Close()
		return t.errorf("create schema %q: %w", t.schema, err)
	}
	// Refused here, before EnsureSchema empties any replace table, rather than
	// when the second of the two is ensured.
	if err := sharedTables(ctx, db, run.Resources); err != nil {
		_ = db.Close()
		return t.errorf("%w", err)
	}
	t.db = db
	return nil
}

// sharedTables fails when two of the run's tables are one table in the
// database: names it compares as equal, such as orders and Orders under a
// case-insensitive collation. The server compares them under the collation of
// its own catalog, which decides how object names match and can differ from
// the data's: an Azure SQL database may keep case-sensitive data with a
// case-insensitive catalog.
func sharedTables(ctx context.Context, db *sql.DB, resources []string) error {
	if len(resources) < 2 {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close() }()
	var catalog string
	if err := conn.QueryRowContext(ctx, `SELECT collation_name FROM sys.all_columns WHERE object_id = OBJECT_ID(N'sys.objects') AND name = N'name'`).Scan(&catalog); err != nil {
		return fmt.Errorf("catalog collation: %w", err)
	}
	if !collationName(catalog) {
		return fmt.Errorf("catalog collation %q is not a collation name", catalog)
	}
	ddl := `CREATE TABLE #filament_tables (i int NOT NULL, name nvarchar(128) COLLATE ` + catalog + ` NOT NULL)` //nolint:gosec // a checked collation name
	if _, err := conn.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("check table names: %w", err)
	}
	defer dropTemp(ctx, conn, `DROP TABLE #filament_tables`)
	const chunk = 500 // two parameters a row, under the limit of 2,100
	for lo := 0; lo < len(resources); lo += chunk {
		hi := min(lo+chunk, len(resources))
		rows := make([]string, 0, hi-lo)
		args := make([]any, 0, 2*(hi-lo))
		for i := lo; i < hi; i++ {
			n := len(args)
			rows = append(rows, fmt.Sprintf("(@p%d, @p%d)", n+1, n+2))
			args = append(args, i, resources[i])
		}
		insert := `INSERT INTO #filament_tables (i, name) VALUES ` + strings.Join(rows, ", ") //nolint:gosec // placeholders only, every value is a parameter
		if _, err := conn.ExecContext(ctx, insert, args...); err != nil {
			return fmt.Errorf("check table names: %w", err)
		}
	}
	var a, b int
	err = conn.QueryRowContext(ctx, `SELECT TOP (1) x.i, y.i FROM #filament_tables AS x JOIN #filament_tables AS y ON y.name = x.name AND y.i > x.i ORDER BY x.i, y.i`).Scan(&a, &b)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("check table names: %w", err)
	}
	return fmt.Errorf("resources %q and %q name the same table in this database", resources[a], resources[b])
}

// cleanupTimeout bounds the drop of a session's temporary table.
const cleanupTimeout = 10 * time.Second

// dropTemp drops a temporary table of conn's session, even when ctx is
// canceled, but waits no longer than cleanupTimeout on a server that stopped
// answering. When the drop fails, the session is discarded instead of going
// back to the pool, where it would keep the table.
func dropTemp(ctx context.Context, conn *sql.Conn, drop string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if _, err := conn.ExecContext(ctx, drop); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}
}

func (t *Sink) modeFor(resource string) filament.WriteMode {
	p, ok := t.policies[resource]
	if !ok {
		p = t.policies[""]
	}
	return p.Capability.Mode
}

// Commit confirms batches that are already durable.
func (t *Sink) Commit(context.Context) error { return nil }

// Abort empties replacement tables and keeps every other table's rows. Upsert
// and merge converge on resume through the key. Append delivers at least once:
// a batch that committed before its checkpoint loads again on resume, so a
// keyless append table can hold its rows twice.
func (t *Sink) Abort(ctx context.Context) error {
	if t.db == nil {
		return nil
	}
	var cleanupErr error
	for resource, tbl := range t.tables {
		if t.modeFor(resource) != filament.WriteReplace || tbl.resumable {
			continue
		}
		if _, err := t.db.ExecContext(ctx, "TRUNCATE TABLE "+tbl.qualified); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("truncate %s: %w", resource, err))
		}
	}
	return cleanupErr
}

// Close releases the pool without reverting durable writes.
func (t *Sink) Close(context.Context) error {
	if t.db != nil {
		_ = t.db.Close()
		t.db = nil
	}
	return nil
}

// collationName reports whether s can be spliced into a COLLATE clause:
// collation names are letters, digits and underscores.
func collationName(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r == '_', r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		default:
			return false
		}
	}
	return true
}
