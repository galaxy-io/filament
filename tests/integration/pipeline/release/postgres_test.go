//go:build integration

package release_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/identity"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/orchestrator"
	"github.com/galaxy-io/filament/internal/modules/streamjanitor"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
	secretpg "github.com/galaxy-io/filament/secret/postgres"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
	"github.com/galaxy-io/filament/worker"
)

const sourceRows = 1000

// harness is the control services over a Postgres control store, with a
// logical-replication source and a sink whose next run can be made to fail.
type harness struct {
	api     *server.Server
	janitor *streamjanitor.Module
	store   *postgres.Store
	source  *pgxpool.Pool
	sink    *pgxpool.Pool
	// failWrites makes every sink opened from now on fail its second batch.
	failWrites func(bool)
}

func newHarness(t *testing.T, ctx context.Context) (*harness, string, string) {
	t.Helper()
	source := testcontainers.Postgres(t, testcontainers.WithLogicalReplication())
	control := testcontainers.Postgres(t, testcontainers.WithDatabase("filament_control"))

	db, err := postgres.NewSQLDB(control.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := postgres.Migrate(db); err != nil {
		t.Fatal(err)
	}
	pool, err := postgres.NewPool(ctx, control.DSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := postgres.New(pool)
	if err := store.EnsureTenant(ctx, filament.DefaultTenantID, "Default"); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	secrets, err := secretpg.New(pool, "default", key)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := source.Pool().Exec(ctx, `CREATE TABLE events (id bigint PRIMARY KEY, name text NOT NULL);
		INSERT INTO events SELECT i, 'row ' || i FROM generate_series(1, 1000) i`); err != nil {
		t.Fatal(err)
	}

	var failing atomic.Bool
	sources := registry.NewSources()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks := registry.NewSinks()
	sinks.Register("postgres", func() filament.Sink {
		if !failing.Load() {
			return pgsink.New()
		}
		return testutil.NewFlakySink(pgsink.New(), 2)
	})

	bus := inproc.New()
	orch := orchestrator.New()
	mods, err := module.MountAll(ctx,
		module.Deps{Bus: bus, DataStore: store, Secrets: secrets, Sources: sources, Sinks: sinks},
		tracker.New(), engine.New(), orch,
	)
	if err != nil {
		t.Fatal(err)
	}
	h := host.New(bus)
	if err := h.Run(ctx, mods...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })

	// The control services reach drivers through the persistent worker, so the
	// release travels the same wire it does in a deployment.
	mux := http.NewServeMux()
	mux.Handle(worker.Handler(worker.Local(sources, sinks)))
	remote := httptest.NewServer(mux)
	t.Cleanup(remote.Close)
	w := worker.Remote(remote.URL)

	janitor := streamjanitor.New(streamjanitor.WithQuiet(0))
	if err := janitor.Mount(ctx, module.Deps{DataStore: store, Secrets: secrets, Worker: w}); err != nil {
		t.Fatal(err)
	}
	return &harness{
		janitor: janitor,
		api:     server.New(w, store, orch, bus, server.WithSecrets(secrets)),
		store:   store,
		source:  source.Pool(), sink: control.Pool(),
		failWrites: failing.Store,
	}, source.DSN(), control.DSN()
}

// pipeline creates a bounded CDC pipeline merging the events table.
func (h *harness) pipeline(t *testing.T, ctx context.Context, sourceDSN, sinkDSN string) (pipelineID, sourceConnectionID string) {
	t.Helper()
	sourceConn, err := h.api.CreateConnection(ctx, connect.NewRequest(&ingestionv1.CreateConnectionRequest{
		Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, Name: "source", Connector: "postgres",
		Config: testutil.MustStruct(t, map[string]any{"dsn": sourceDSN, "replication": "cdc"}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	sinkConn, err := h.api.CreateConnection(ctx, connect.NewRequest(&ingestionv1.CreateConnectionRequest{
		Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, Name: "warehouse", Connector: "postgres",
		Config: testutil.MustStruct(t, map[string]any{"dsn": sinkDSN}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	created, err := h.api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "cdc"}))
	if err != nil {
		t.Fatal(err)
	}
	pipelineID = created.Msg.GetPipeline().GetId()
	if _, err := h.api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
		PipelineId: pipelineID,
		Graph: &ingestionv1.PipelineGraph{
			Nodes: []*ingestionv1.PipelineNode{
				{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: sourceConn.Msg.GetConnection().GetId()},
				{
					Id: "dst", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: sinkConn.Msg.GetConnection().GetId(),
					Config: testutil.MustStruct(t, map[string]any{"schema": "dst"}),
				},
			},
			Edges: []*ingestionv1.PipelineEdge{{FromNode: "src", ToNode: "dst", Resource: "events", WriteMode: ingestionv1.WriteMode_WRITE_MODE_MERGE}},
		},
	})); err != nil {
		t.Fatal(err)
	}
	return pipelineID, sourceConn.Msg.GetConnection().GetId()
}

func (h *harness) run(t *testing.T, ctx context.Context, pipelineID, token string, want filament.RunStatus) {
	t.Helper()
	resp, err := h.api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{
		PipelineId: pipelineID, ClientToken: token,
		Options: &ingestionv1.RunOptions{BatchMaxRows: 100},
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range resp.Msg.GetEdgeRuns() {
		final := testutil.WaitForStatuses(t, ctx, h.store, filament.DefaultTenantID, filament.RunID(edge.GetRun().GetId()),
			filament.RunCompleted, filament.RunFailed, filament.RunPartial)
		if final.Status != want {
			t.Fatalf("run status = %v (error %q), want %v", final.Status, final.Error, want)
		}
	}
}

// consumers counts Filament's slots and publications on the source.
func (h *harness) consumers(t *testing.T, ctx context.Context) (slots, publications int) {
	t.Helper()
	if err := h.source.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM pg_replication_slots WHERE slot_name LIKE 'filament\_%'),
		(SELECT count(*) FROM pg_publication WHERE pubname LIKE 'filament\_%')`).Scan(&slots, &publications); err != nil {
		t.Fatal(err)
	}
	return slots, publications
}

// sweep runs one janitor pass and reports what is left on the source.
func (h *harness) sweep(t *testing.T, ctx context.Context) (slots, publications int) {
	t.Helper()
	if err := h.janitor.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	return h.consumers(t, ctx)
}

func (h *harness) sinkRows(t *testing.T, ctx context.Context) (rows int) {
	t.Helper()
	if err := h.sink.QueryRow(ctx, "SELECT count(*) FROM dst.events").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

// fail runs the pipeline with a sink that rejects its second batch.
func (h *harness) fail(t *testing.T, ctx context.Context, pipelineID, token string) {
	t.Helper()
	h.failWrites(true)
	defer h.failWrites(false)
	h.run(t, ctx, pipelineID, token, filament.RunFailed)
}

// setup returns a harness with one CDC pipeline and its source connection.
func setup(t *testing.T) (context.Context, *harness, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(identity.WithTenant(t.Context(), filament.DefaultTenantID), 5*time.Minute)
	t.Cleanup(cancel)
	h, sourceDSN, sinkDSN := newHarness(t, ctx)
	pipelineID, connectionID := h.pipeline(t, ctx, sourceDSN, sinkDSN)
	return ctx, h, pipelineID, connectionID
}

func TestFailedFirstRunReleasesSlot(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	h.fail(t, ctx, pipelineID, "fails")
	if slots, publications := h.consumers(t, ctx); slots != 1 || publications != 1 {
		t.Fatalf("the failed run left %d slot(s) and %d publication(s), want one of each to release", slots, publications)
	}
	if slots, publications := h.sweep(t, ctx); slots != 0 || publications != 0 {
		t.Fatalf("after the sweep the source holds %d slot(s) and %d publication(s), want none", slots, publications)
	}

	h.run(t, ctx, pipelineID, "retries", filament.RunCompleted)
	if rows := h.sinkRows(t, ctx); rows != sourceRows {
		t.Fatalf("the retry delivered %d rows, want %d", rows, sourceRows)
	}
}

// A stream with a saved position is what a later run resumes from, so a
// failure after the first success must keep it.
func TestFailureAfterASavedPositionKeepsSlot(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	h.run(t, ctx, pipelineID, "succeeds", filament.RunCompleted)
	if _, err := h.source.Exec(ctx, "INSERT INTO events SELECT i, 'late ' || i FROM generate_series(1001, 1500) i"); err != nil {
		t.Fatal(err)
	}
	h.fail(t, ctx, pipelineID, "fails")
	if slots, publications := h.sweep(t, ctx); slots != 1 || publications != 1 {
		t.Fatalf("a resumable stream has %d slot(s) and %d publication(s), want one of each", slots, publications)
	}
	h.run(t, ctx, pipelineID, "resumes", filament.RunCompleted)
	if rows := h.sinkRows(t, ctx); rows != sourceRows+500 {
		t.Fatalf("after resuming the sink has %d rows, want %d", rows, sourceRows+500)
	}
}

func TestDeletedPipelineReleasesSlot(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	h.run(t, ctx, pipelineID, "succeeds", filament.RunCompleted)
	if slots, _ := h.sweep(t, ctx); slots != 1 {
		t.Fatalf("a live pipeline has %d slot(s), want 1", slots)
	}
	if _, err := h.api.DeletePipeline(ctx, connect.NewRequest(&ingestionv1.DeletePipelineRequest{Id: pipelineID})); err != nil {
		t.Fatal(err)
	}
	if slots, publications := h.sweep(t, ctx); slots != 0 || publications != 0 {
		t.Fatalf("a deleted pipeline left %d slot(s) and %d publication(s)", slots, publications)
	}
}

// Deleting the connection removes its credentials, so its consumers are
// released first rather than left for the sweep.
func TestDeletedConnectionReleasesSlot(t *testing.T) {
	ctx, h, pipelineID, connectionID := setup(t)

	h.run(t, ctx, pipelineID, "succeeds", filament.RunCompleted)
	if _, err := h.api.DeletePipeline(ctx, connect.NewRequest(&ingestionv1.DeletePipelineRequest{Id: pipelineID})); err != nil {
		t.Fatal(err)
	}
	if _, err := h.api.DeleteConnection(ctx, connect.NewRequest(&ingestionv1.DeleteConnectionRequest{Id: connectionID})); err != nil {
		t.Fatal(err)
	}
	if slots, publications := h.consumers(t, ctx); slots != 0 || publications != 0 {
		t.Fatalf("deleting the connection left %d slot(s) and %d publication(s)", slots, publications)
	}
}
