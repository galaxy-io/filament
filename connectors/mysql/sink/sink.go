package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/tunnel"
	mysqlconnection "github.com/galaxy-io/filament/connectors/mysql/internal/connection"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// Sink loads each resource into its own typed table with native columns. The engine
// calls EnsureSchema(resource, schema) up front, Sink builds one typed table per
// resource, then each batch is streamed straight into it with LOAD DATA LOCAL
// INFILE (REPLACE for upsert; merge stages through a per-connection temp
// table). The server must allow local_infile. It implements
// filament.Schematized; the engine only runs schema discovery for sinks that do.
type Sink struct {
	sinkstate.SingleWrite
	evolution         schema.Policy
	db                *sql.DB
	tunnel            *tunnel.Tunnel
	reverseTunnelHost string
	run               filament.RunID
	database          string
	policies          map[string]filament.WritePolicy
	written           atomic.Int64

	// isolate is set when the run isolates resource failures. Only then does
	// lifecycle gate Apply, so a strict run behaves exactly as before.
	isolate   bool
	lifecycle sinkstate.Lifecycle

	// tables is populated entirely during the engine's pre-extract EnsureSchema pass
	// (sequential), then only read by concurrent Write calls — no lock needed.
	tables map[string]*table
}

// table is one resource's ensured destination: its identifiers, the LOAD DATA
// renderer, and the merge path's temp table and fold. resumable marks a
// table whose writes are idempotent by key, so a resume must preserve its rows.
type table struct {
	model              rowmodel.Schema
	input              *arrow.Schema
	qualified          string
	idents             []string // quoted column names, schema order
	keyIdx             []int    // primary-key positions in schema order
	replacementPending bool
	resumable          bool
	rows               *loader // LOAD DATA renderer over every column
	json               []bool  // columns of type json, loaded through a utf8mb4 conversion

	// The merge path's temp table (its name, DDL, load columns and their JSON
	// marks), the two statements that fold it, and the join delete of the
	// direct path. Empty for a keyless table. exactKeys picks the direct path.
	mask, mergeTemp, mergeTempSQL  string
	mergeIdents                    []string
	mergeJSON                      []bool
	mergeDeleteSQL, mergeUpsertSQL string
	directDeleteSQL                string
	exactKeys                      bool
}

// resumableFor reports whether one resource's writes are idempotent by key —
// an upsert or CDC merge under its bound write policy.
func (t *Sink) resumableFor(resource string) bool {
	mode := t.modeFor(resource)
	return mode == filament.WriteUpsert || mode == filament.WriteMerge
}

func (t *Sink) modeFor(resource string) filament.WriteMode {
	p, ok := t.policies[resource]
	if !ok {
		p = t.policies[""]
	}
	return p.Capability.Mode
}

// New returns an unconfigured sink. Open wires it to the database.
func New() *Sink { return &Sink{} }

var (
	_ filament.Sink              = (*Sink)(nil)
	_ filament.ConfigValidatable = (*Sink)(nil)
	_ filament.LiveValidatable   = (*Sink)(nil)
	_ filament.Schematized       = (*Sink)(nil)
)

// Name identifies this sink implementation.
func (t *Sink) Name() string { return "mysql" }

// Validate checks connection syntax without opening a network connection.
func (t *Sink) Validate(cfg filament.Config) error {
	if _, err := schemaPolicy(cfg.String("schema_evolution")); err != nil {
		return err
	}
	if _, err := mysqlconnection.Resolve(cfg, t.reverseTunnelHost); err != nil {
		return fmt.Errorf("mysql sink: connection config: %w", err)
	}
	return nil
}

// TestConnection pings MySQL through a short-lived pool. It intentionally
// clears the database name so validating a new destination does not require
// that Open's CREATE DATABASE step has already run.
func (t *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	resolved, err := mysqlconnection.Resolve(cfg, t.reverseTunnelHost)
	if err != nil {
		return fmt.Errorf("mysql sink: connection config: %w", err)
	}
	resolved.DriverConfig.DBName = ""
	if err := mysqlconnection.Test(ctx, resolved); err != nil {
		return fmt.Errorf("mysql sink: %w", err)
	}
	return nil
}

// Open reads dsn/database and opens a pool sized for the run's write parallelism. It
// does no DDL beyond CREATE DATABASE — tables are created per resource by
// EnsureSchema before extraction.
func (t *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	return t.open(ctx, run, true)
}

// OpenInspection skips database creation and uses the existing catalog.
func (t *Sink) OpenInspection(ctx context.Context, cfg filament.Config) error {
	return t.open(ctx, filament.RunSpec{Sink: filament.Ref{Config: cfg.Raw()}}, false)
}

func (t *Sink) open(ctx context.Context, run filament.RunSpec, create bool) error {
	cfg := filament.NewConfig(run.Sink.Config)
	policy, err := schemaPolicy(cfg.String("schema_evolution"))
	if err != nil {
		return err
	}
	t.evolution = policy
	resolved, err := mysqlconnection.Resolve(cfg, t.reverseTunnelHost)
	if err != nil {
		return fmt.Errorf("mysql sink: connection config: %w", err)
	}
	mc := resolved.DriverConfig
	t.database = mc.DBName
	if v := cfg.String("database"); v != "" {
		t.database = v
	}
	if t.database == "" {
		return fmt.Errorf("mysql sink: dsn has no database and \"database\" is unset")
	}
	t.tunnel = resolved.Tunnel
	t.run = run.Run
	t.policies = run.WritePolicies
	t.written.Store(0)
	t.tables = map[string]*table{}
	t.isolate = run.Options.IsolateResourceFailures
	t.lifecycle = sinkstate.Lifecycle{}

	if create {
		bootstrap := *mc
		bootstrap.DBName = ""
		bdb, err := mysqlconnection.Open(ctx, mysqlconnection.Resolved{DriverConfig: &bootstrap})
		if err != nil {
			return fmt.Errorf("mysql sink: open: %w", err)
		}
		_, err = bdb.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+quoteIdent(t.database))
		_ = bdb.Close()
		if err != nil {
			t.release()
			return fmt.Errorf("mysql sink: create database %q: %w", t.database, err)
		}
		mc.DBName = t.database
	} else {
		// Inspection queries information_schema by name, even before creation.
		mc.DBName = ""
	}
	// The source renders timestamps in UTC; a same-engine timestamp column must
	// read them back in the same zone.
	if mc.Params == nil {
		mc.Params = map[string]string{}
	}
	mc.Params["time_zone"] = "'+00:00'"
	db, err := mysqlconnection.Open(ctx, resolved)
	if err != nil {
		return fmt.Errorf("mysql sink: open: %w", err)
	}
	if n := run.Options.SnapshotParallelism; n > 0 {
		db.SetMaxOpenConns(max(n, 4))
	}
	t.db = db
	if t.isolate {
		t.lifecycle.Open()
	}
	return nil
}

// Begin admits the run's single write and, under isolation, opens the
// lifecycle that tracks resource and session failures.
func (t *Sink) Begin(ctx context.Context) error {
	if err := t.SingleWrite.Begin(ctx); err != nil {
		return err
	}
	if t.isolate {
		return t.lifecycle.MarkBegun()
	}
	return nil
}

// Commit confirms batches that are already durable. Close releases the pool.
// Under isolation a session failure rejects the commit.
func (t *Sink) Commit(context.Context) error {
	if t.isolate {
		return t.lifecycle.MarkCommitted()
	}
	return nil
}

// Abort clears only non-resumable replacement tables. Durable append, merge,
// and upsert effects must survive cleanup of a later failed write.
func (t *Sink) Abort(ctx context.Context) error {
	if t.isolate {
		_ = t.lifecycle.MarkAborted()
	}
	if t.db == nil {
		return nil
	}
	// A resumable table keeps its partial load so a later resume can finish it — don't
	// truncate. (The engine also skips Abort on a resumable failure; this guards any
	// other Abort path.)
	var cleanupErr error
	for resource, tbl := range t.tables {
		if t.modeFor(resource) != filament.WriteReplace || tbl.resumable || tbl.replacementPending {
			continue
		}
		if _, err := t.db.ExecContext(ctx, "TRUNCATE "+tbl.qualified); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("truncate %s: %w", resource, err))
		}
	}
	return cleanupErr
}

func (t *Sink) release() {
	if t.db != nil {
		_ = t.db.Close()
		t.db = nil
	}
	_ = t.tunnel.Close()
	t.tunnel = nil
}

// Close releases session resources without reverting durable writes.
func (t *Sink) Close(ctx context.Context) error { t.release(); return nil }

var _ filament.ReverseTunnelUser = (*Sink)(nil)

// UseReverseTunnelHost sets where this deployment's reverse SSH tunnels listen.
func (t *Sink) UseReverseTunnelHost(host string) {
	t.reverseTunnelHost = host
}
