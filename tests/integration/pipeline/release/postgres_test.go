//go:build integration

package release_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/galaxy-io/modules/identity"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/arrowbatch"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/datastore/postgres"
	"github.com/galaxy-io/filament/eventbus"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/orchestrator"
	"github.com/galaxy-io/filament/internal/modules/streamjanitor"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
	secretpg "github.com/galaxy-io/filament/secret/postgres"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/telemetry"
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
	// holdWrites makes the next sink wait in its first write. It reports when
	// that write is reached and resumes it when the returned func is called.
	holdWrites func() (reached <-chan struct{}, resume func())
	// holdCommit is holdWrites for the next sink's commit, which a run reaches
	// only after it has confirmed its replication stream.
	holdCommit func() (reached <-chan struct{}, resume func())
	bus        eventbus.Bus
}

// gate holds one write, or with commit set one commit, until told to go on.
type gate struct {
	reached, resume chan struct{}
	commit          bool
	once            sync.Once
}

func (g *gate) wait(ctx context.Context) {
	g.once.Do(func() {
		close(g.reached)
		select {
		case <-g.resume:
		case <-ctx.Done():
		}
	})
}

// gatedSink takes the armed gate when a run opens it, never when the catalog
// builds a sink to read its spec, then waits in that run's first write or its
// commit.
type gatedSink struct {
	*pgsink.Sink
	armed *atomic.Pointer[gate]
	gate  *gate
}

func (s *gatedSink) Open(ctx context.Context, run filament.RunSpec) error {
	s.gate = s.armed.Swap(nil)
	return s.Sink.Open(ctx, run)
}

func (s *gatedSink) Apply(ctx context.Context, batch *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	if g := s.gate; g != nil && !g.commit {
		g.wait(ctx)
	}
	return s.Sink.Apply(ctx, batch, opts)
}

func (s *gatedSink) Commit(ctx context.Context) error {
	if g := s.gate; g != nil && g.commit {
		g.wait(ctx)
	}
	return s.Sink.Commit(ctx)
}

// hold arms a gate for the next sink a run opens.
func hold(armed *atomic.Pointer[gate], commit bool) (<-chan struct{}, func()) {
	g := &gate{reached: make(chan struct{}), resume: make(chan struct{}), commit: commit}
	armed.Store(g)
	return g.reached, sync.OnceFunc(func() { close(g.resume) })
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
	var armed atomic.Pointer[gate]
	sources := registry.NewSources()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks := registry.NewSinks()
	sinks.Register("postgres", func() filament.Sink {
		if failing.Load() {
			return testutil.NewFlakySink(pgsink.New(), 2)
		}
		return &gatedSink{Sink: pgsink.New(), armed: &armed}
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
		holdWrites: func() (<-chan struct{}, func()) { return hold(&armed, false) },
		holdCommit: func() (<-chan struct{}, func()) { return hold(&armed, true) },
		bus:        bus,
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

// outcome waits for the run that was reaped to report for itself.
func (h *harness) outcome(t *testing.T, ctx context.Context, run filament.RunID) filament.RunState {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		state, err := h.store.LoadRun(ctx, filament.DefaultTenantID, run)
		if err != nil {
			t.Fatal(err)
		}
		// A completed run keeps the reaper's error text, so either one moving
		// shows the run has reported.
		if state.Status != filament.RunFailed || state.Error != "reaped: no progress" {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatal("the reaped run never reported an outcome")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// positions counts the saved positions of a pipeline's tables.
func (h *harness) positions(t *testing.T, ctx context.Context, pipelineID string) (n int) {
	t.Helper()
	if err := h.store.Pool().QueryRow(ctx,
		"SELECT count(*) FROM pipeline_resource_checkpoints WHERE pipeline_id = $1", pipelineID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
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
	ctx, cancel := context.WithTimeout(identity.WithTenant(t.Context(), string(filament.DefaultTenantID)), 5*time.Minute)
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

// A stream can be given up while a run is still executing, such as when a
// workload probe reports a worker gone that is not. That run must not save a
// position on the retired stream: no later run would resume from it.
func TestRunThatOutlivesItsStreamDoesNotCommit(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	reached, resume := h.holdWrites()
	defer resume()
	resp, err := h.api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{
		PipelineId: pipelineID, ClientToken: "outlives",
		Options: &ingestionv1.RunOptions{BatchMaxRows: 100},
	}))
	if err != nil {
		t.Fatal(err)
	}
	run := filament.RunID(resp.Msg.GetEdgeRuns()[0].GetRun().GetId())
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("the run never wrote")
	}

	// What the reaper publishes for a run whose workload it found gone.
	if err := events.Emit(ctx, h.bus, events.RunFailed,
		events.Envelope{Tenant: filament.DefaultTenantID, Run: run, At: time.Now()},
		events.RunFailedEvent{Error: "reaped: no progress", ErrorType: telemetry.ErrorTypeWorkerLost},
	); err != nil {
		t.Fatal(err)
	}
	testutil.WaitStatus(t, ctx, h.store, filament.DefaultTenantID, run, filament.RunFailed)
	// The sweep retires the stream even when the slot cannot be dropped yet.
	retired, err := h.store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
	if err != nil || retired != 1 {
		t.Fatalf("retired %d streams, %v", retired, err)
	}
	resume()

	// Wait for the run's own outcome, which follows the reaper's.
	state := h.outcome(t, ctx, run)
	if state.Status != filament.RunFailed {
		t.Fatalf("the run that lost its stream ended as %v (error %q)", state.Status, state.Error)
	}
	if saved := h.positions(t, ctx, pipelineID); saved != 0 {
		t.Fatalf("%d position(s) saved on a retired stream", saved)
	}

	h.run(t, ctx, pipelineID, "retries", filament.RunCompleted)
	if rows := h.sinkRows(t, ctx); rows != sourceRows {
		t.Fatalf("the retry delivered %d rows, want %d", rows, sourceRows)
	}
	if slots, _ := h.sweep(t, ctx); slots != 1 {
		t.Fatalf("%d slot(s) on the source, want only the retry's", slots)
	}
}

// The pre-commit check cannot see a stream retired after it. A run reaped
// while it was committing reports its own outcome once the commit lands, and
// the store refuses its position, so the run stays failed instead of reporting
// completed, and the next run starts a new stream.
func TestRunThatCommitsAfterItsStreamRetiredFails(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	reached, resume := h.holdCommit()
	defer resume()
	resp, err := h.api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{
		PipelineId: pipelineID, ClientToken: "commits-late",
		Options: &ingestionv1.RunOptions{BatchMaxRows: 100},
	}))
	if err != nil {
		t.Fatal(err)
	}
	run := filament.RunID(resp.Msg.GetEdgeRuns()[0].GetRun().GetId())
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("the run never committed")
	}

	if err := events.Emit(ctx, h.bus, events.RunFailed,
		events.Envelope{Tenant: filament.DefaultTenantID, Run: run, At: time.Now()},
		events.RunFailedEvent{Error: "reaped: no progress", ErrorType: telemetry.ErrorTypeWorkerLost},
	); err != nil {
		t.Fatal(err)
	}
	testutil.WaitStatus(t, ctx, h.store, filament.DefaultTenantID, run, filament.RunFailed)
	retired, err := h.store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{})
	if err != nil || retired != 1 {
		t.Fatalf("retired %d streams, %v", retired, err)
	}
	resume()

	state := h.outcome(t, ctx, run)
	if state.Status != filament.RunFailed || !strings.Contains(state.Error, "replication stream retired") {
		t.Fatalf("the run that committed after its stream retired ended as %v (error %q)", state.Status, state.Error)
	}
	if state.RefusedOutcomeSeq == 0 {
		t.Fatal("the refusal was not stored with the failed outcome")
	}
	if saved := h.positions(t, ctx, pipelineID); saved != 0 {
		t.Fatalf("%d position(s) saved on a retired stream", saved)
	}

	h.run(t, ctx, pipelineID, "retries", filament.RunCompleted)
	if rows := h.sinkRows(t, ctx); rows != sourceRows {
		t.Fatalf("the retry left %d rows, want %d", rows, sourceRows)
	}
	if slots, _ := h.sweep(t, ctx); slots != 1 {
		t.Fatalf("%d slot(s) on the source, want only the retry's", slots)
	}
}

// Without a workload probe the reaper can fail a run whose worker is still
// executing. Its stream is kept for it, so when the worker finishes, the run
// completes and saves its position on the stream the next run resumes from.
func TestUnprovenReapKeepsTheStreamForTheRun(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	reached, resume := h.holdWrites()
	defer resume()
	resp, err := h.api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{
		PipelineId: pipelineID, ClientToken: "reaped-unproven",
		Options: &ingestionv1.RunOptions{BatchMaxRows: 100},
	}))
	if err != nil {
		t.Fatal(err)
	}
	run := filament.RunID(resp.Msg.GetEdgeRuns()[0].GetRun().GetId())
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("the run never wrote")
	}

	// What the reaper publishes for a stale run when no probe can see its worker.
	if err := events.Emit(ctx, h.bus, events.RunFailed,
		events.Envelope{Tenant: filament.DefaultTenantID, Run: run, At: time.Now()},
		events.RunFailedEvent{Error: "reaped: no progress", ErrorType: telemetry.ErrorTypeWorkerLost, Unproven: true},
	); err != nil {
		t.Fatal(err)
	}
	testutil.WaitStatus(t, ctx, h.store, filament.DefaultTenantID, run, filament.RunFailed)
	if retired, err := h.store.RetireReleasableReplicationStreams(ctx, filament.ReplicationStreamReleaseFilter{}); err != nil || retired != 0 {
		t.Fatalf("retired %d streams, %v; want the reaped run's stream kept", retired, err)
	}
	resume()

	state := h.outcome(t, ctx, run)
	if state.Status != filament.RunCompleted {
		t.Fatalf("the reaped run ended as %v (error %q), want completed", state.Status, state.Error)
	}
	if saved := h.positions(t, ctx, pipelineID); saved == 0 {
		t.Fatal("the run that kept its stream saved no position")
	}
	if slots, _ := h.sweep(t, ctx); slots != 1 {
		t.Fatalf("%d slot(s) on the source, want the run's own", slots)
	}
	if rows := h.sinkRows(t, ctx); rows != sourceRows {
		t.Fatalf("the sink has %d rows, want %d", rows, sourceRows)
	}
}

// Admission replaces a stream that has had time to save a position and never
// did. A run reaped without proof holds its stream until its own outcome
// folds, so admission while the worker is still committing, before the tracker
// promotes its position, keeps the stream, and the run saves its position on
// it.
func TestAdmissionKeepsTheStreamOfAnUnprovenReap(t *testing.T) {
	ctx, h, pipelineID, _ := setup(t)

	reached, resume := h.holdCommit()
	defer resume()
	resp, err := h.api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{
		PipelineId: pipelineID, ClientToken: "admitted-while-held",
		Options: &ingestionv1.RunOptions{BatchMaxRows: 100},
	}))
	if err != nil {
		t.Fatal(err)
	}
	run := filament.RunID(resp.Msg.GetEdgeRuns()[0].GetRun().GetId())
	select {
	case <-reached:
	case <-ctx.Done():
		t.Fatal("the run never committed")
	}
	if err := events.Emit(ctx, h.bus, events.RunFailed,
		events.Envelope{Tenant: filament.DefaultTenantID, Run: run, At: time.Now()},
		events.RunFailedEvent{Error: "reaped: no progress", ErrorType: telemetry.ErrorTypeWorkerLost, Unproven: true},
	); err != nil {
		t.Fatal(err)
	}
	state := testutil.WaitStatus(t, ctx, h.store, filament.DefaultTenantID, run, filament.RunFailed)
	held, err := h.store.LoadReplicationStream(ctx, state.Request.ReplicationStream.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Old enough to be abandoned, with no position saved.
	if _, err := h.store.Pool().Exec(ctx,
		"UPDATE replication_streams SET created_at = now() - interval '1 hour' WHERE id = $1", held.ID); err != nil {
		t.Fatal(err)
	}
	admitted, err := h.store.ResolveReplicationStream(ctx, held)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.ID != held.ID {
		t.Fatalf("admission replaced the held stream %s with %s", held.ID, admitted.ID)
	}
	resume()

	if state := h.outcome(t, ctx, run); state.Status != filament.RunCompleted {
		t.Fatalf("the reaped run ended as %v (error %q), want completed", state.Status, state.Error)
	}
	var onStream int
	if err := h.store.Pool().QueryRow(ctx, `SELECT count(*)
		FROM pipeline_resource_checkpoints k
		JOIN replication_stream_resources m ON m.id = k.replication_stream_resource_id
		WHERE m.replication_stream_id = $1`, held.ID).Scan(&onStream); err != nil {
		t.Fatal(err)
	}
	if onStream == 0 {
		t.Fatal("the run saved no position on the stream it kept")
	}
	if rows := h.sinkRows(t, ctx); rows != sourceRows {
		t.Fatalf("the sink has %d rows, want %d", rows, sourceRows)
	}
}
