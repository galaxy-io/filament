package postgres

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/tunnel"
	pgconnection "github.com/galaxy-io/filament/connectors/postgres/internal/connection"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// Sink loads each resource into its own typed table with native columns. The engine
// calls EnsureSchema(resource, schema) up front — Sink builds one typed table per
// resource — then batches are staged for replacement, appended directly, or sent
// through a per-connection temp table into an upsert or delete (upsert, merge). It
// implements filament.Schematized; the engine only runs schema discovery for sinks
// that do.
type Sink struct {
	evolution           schema.Policy
	transactionalWrites bool
	transformedWrite    bool
	writeMu             sync.Mutex
	session             writeSession
	replacements        replacementWrite

	pool              *pgxpool.Pool
	serverVersion     int // server_version_num, known once the sink is open
	run               filament.RunID
	schema            string
	dsn               string
	tunnel            *tunnel.Tunnel
	reverseTunnelHost string
	policies          map[string]filament.WritePolicy
	written           atomic.Int64

	// Bounded runs prepare tables before extraction. Continuous runs may also
	// prepare inferred schemas on their single writer inside the active epoch.
	tablesMu sync.RWMutex
	tables   map[string]*table
}

// table is one resource's ensured destination: its identifiers, column types, the
// COPY renderers, and the prebuilt statements of the key-based paths.
type table struct {
	input      *arrow.Schema
	model      rowmodel.Schema
	qualified  string
	idents     []string // sanitized column names, schema order
	types      []string // Postgres column types, schema order
	keyIdx     []int    // primary-key positions in schema order
	addColumns []string // legacy replacement DDL, applied only after transactional truncate
	// directText marks a legacy-mode table whose live column types differ
	// from the desired types. COPY into it, or into a replacement stage
	// built from its live types, must use the text format, because a binary
	// payload carries no type information and the server would reinterpret
	// the bytes as the live type. Temp table folds are unaffected, their
	// temp tables carry the desired types.
	directText bool

	mu               sync.Mutex
	copySchema       *arrow.Schema
	copier           *copier
	directCopySchema *arrow.Schema
	directCopier     *copier

	// Key-based paths land in a per-connection temp table (rows with their
	// position for the upsert, and with their operation too for the merge) and
	// fold from there; the statements are built once.
	tempSQL, upsertSQL, mergeTempSQL, mergeSQL string
	temp, mergeTemp, partialTemp               string
}

func (t *Sink) modeFor(resource string) filament.WriteMode {
	p, ok := t.policies[resource]
	if !ok {
		p = t.policies[""]
	}
	return p.Capability.Mode
}

const defaultSchema = "public"

// New returns an unconfigured sink. Open wires it to the database.
func New() *Sink { return &Sink{schema: defaultSchema} }

var (
	_ filament.Sink              = (*Sink)(nil)
	_ filament.ConfigValidatable = (*Sink)(nil)
	_ filament.LiveValidatable   = (*Sink)(nil)
	_ filament.Schematized       = (*Sink)(nil)
)

// Name identifies this sink implementation.
func (t *Sink) Name() string { return "postgres" }

// Validate checks connection syntax without opening a network connection.
func (t *Sink) Validate(cfg filament.Config) error {
	if _, err := schemaPolicy(cfg.String("schema_evolution")); err != nil {
		return err
	}
	if _, err := pgconnection.Resolve(cfg, t.reverseTunnelHost); err != nil {
		return fmt.Errorf("postgres sink: connection config: %w", err)
	}
	return nil
}

// TestConnection opens a short-lived pool and verifies the configured
// credentials without creating the destination schema.
func (t *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	resolved, err := pgconnection.Resolve(cfg, t.reverseTunnelHost)
	if err != nil {
		return fmt.Errorf("postgres sink: connection config: %w", err)
	}
	if err := pgconnection.Test(ctx, resolved); err != nil {
		return fmt.Errorf("postgres sink: %w", err)
	}
	return nil
}

// Open reads dsn/schema and opens a pool sized for the run's write parallelism. It
// does no DDL — tables are created per resource by EnsureSchema before extraction.
func (t *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	t.transformedWrite = run.Transform != ""
	t.transactionalWrites = false
	t.replacements = replacementWrite{}
	for _, policy := range run.WritePolicies {
		if policy.Capability.Mode == filament.WriteReplace {
			if t.replacements.tables == nil {
				t.replacements.tables = make(map[string]*replacement)
			}
			continue
		}
		if policy.Capability.Durability == filament.DurabilityAfterCommit {
			t.transactionalWrites = true
		}
	}

	if t.transactionalWrites {
		for _, policy := range run.WritePolicies {
			if policy.Capability.Durability != filament.DurabilityAfterCommit || (policy.Capability.Mode != filament.WriteAppend && policy.Capability.Mode != filament.WriteMerge && policy.Capability.Mode != filament.WriteUpsert) {
				return fmt.Errorf("postgres sink: commit-durable sessions require append, upsert, or merge policies for every resource")
			}
		}
	}
	if err := t.open(ctx, run, true); err != nil {
		return err
	}
	t.session.lifecycle.Open()
	return nil
}

// OpenInspection opens only the catalog connection, without creating a schema.
func (t *Sink) OpenInspection(ctx context.Context, cfg filament.Config) error {
	if err := t.open(ctx, filament.RunSpec{Sink: filament.Ref{Config: cfg.Raw()}}, false); err != nil {
		return err
	}
	t.session.lifecycle.Open()
	return nil
}

func (t *Sink) open(ctx context.Context, run filament.RunSpec, create bool) error {
	cfg := filament.NewConfig(run.Sink.Config)
	policy, err := schemaPolicy(cfg.String("schema_evolution"))
	if err != nil {
		return err
	}
	t.evolution = policy
	if policy != "" && cfg.String("schema") != "" && !validIdentifier(cfg.String("schema")) {
		return fmt.Errorf("invalid PostgreSQL schema name")
	}
	resolved, err := pgconnection.Resolve(cfg, t.reverseTunnelHost)
	if err != nil {
		return fmt.Errorf("postgres sink: connection config: %w", err)
	}
	t.dsn = resolved.DSN
	t.tunnel = resolved.Tunnel
	if v := cfg.String("schema"); v != "" {
		t.schema = v
	}
	t.run = run.Run
	t.policies = run.WritePolicies
	t.written.Store(0)
	t.tables = map[string]*table{}

	poolCfg := resolved.DriverConfig
	if t.replacements.tables != nil {
		// One connection can be held for staging while other resources use the pool.
		poolCfg.MaxConns = max(poolCfg.MaxConns, 2)
	}
	if n := run.Options.SnapshotParallelism; n > 0 && n <= math.MaxInt32 {
		poolCfg.MaxConns = max(poolCfg.MaxConns, int32(n))
	}
	pool, err := pgconnection.Open(ctx, resolved)
	if err != nil {
		return fmt.Errorf("postgres sink: open pool: %w", err)
	}
	t.pool = pool
	if err := t.pool.QueryRow(ctx, "SELECT current_setting('server_version_num')::int").Scan(&t.serverVersion); err != nil {
		t.release()
		return fmt.Errorf("postgres sink: read server version: %w", err)
	}
	if !create {
		return nil
	}
	if _, err := t.pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{t.schema}.Sanitize()); err != nil {
		t.release()
		return fmt.Errorf("postgres sink: create schema %q: %w", t.schema, err)
	}
	return nil
}

func (t *Sink) release() {
	if t.pool != nil {
		t.pool.Close()
		t.pool = nil
	}
	_ = t.tunnel.Close()
	t.tunnel = nil
}

func (t *Sink) tableFor(resource string) *table {
	t.tablesMu.RLock()
	defer t.tablesMu.RUnlock()
	return t.tables[resource]
}

var _ filament.ReverseTunnelUser = (*Sink)(nil)

// UseReverseTunnelHost sets where this deployment's reverse SSH tunnels listen.
func (t *Sink) UseReverseTunnelHost(host string) {
	t.reverseTunnelHost = host
}
