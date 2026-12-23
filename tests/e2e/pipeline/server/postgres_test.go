//go:build e2e

package server_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/galaxy-io/modules/identity"

	"github.com/galaxy-io/modules/secret"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	pgsink "github.com/galaxy-io/filament/connectors/postgres/sink"
	pgsource "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/eventbus/host"
	"github.com/galaxy-io/filament/eventbus/inproc"
	"github.com/galaxy-io/filament/internal/modules/engine"
	"github.com/galaxy-io/filament/internal/modules/orchestrator"
	"github.com/galaxy-io/filament/internal/modules/tracker"
	"github.com/galaxy-io/filament/module"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/server"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	gxtc "github.com/galaxy-io/filament/tests/testcontainers"
	"github.com/galaxy-io/filament/tests/testcontainers/seed"
	"github.com/galaxy-io/filament/worker"
)

// TestPostgresPipelineThroughServer drives the full SaaS control-plane flow the
// connections refactor was built for: two Postgres containers (a TPC-H-seeded
// source and an empty sink), then — entirely through the connect Server API —
// create a source Connection, create a sink Connection, create a Pipeline that
// references them, and run it. It asserts the run completes and every routed
// table lands in the sink with a matching row count.
//
// It also exercises the connection/pipeline scope split: dsn lives on the
// Connection (CONNECTION-scoped); the sink node carries a PIPELINE overlay
// (schema, mode) that merges over the connection config at run time.
func TestPostgresPipelineThroughServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	ctx = identity.WithTenant(ctx, "t1")
	defer cancel()

	testutil.RegisterTPCHSmokeScenario()
	src := gxtc.Postgres(t)
	dst := gxtc.Postgres(t)

	sc, ok := seed.Get("tpch-sf0.01")
	if !ok {
		t.Fatal("tpch-sf0.01 seed scenario was not registered")
	}
	if _, err := sc.Seeders["postgres"](ctx, src.DSN()); err != nil {
		t.Fatalf("seed postgres tpch: %v", err)
	}

	// Engine wiring: in-process bus + memory store + orchestrator/engine/tracker.
	sources := registry.NewSources()
	sources.Register("postgres", func() filament.Source { return pgsource.New() })
	sinks := registry.NewSinks()
	sinks.Register("postgres", func() filament.Sink { return pgsink.New() })

	bus := inproc.New()
	store := sqlite.NewMemory()
	secrets := newMemorySecrets()
	orch := orchestrator.New()
	mods, err := module.MountAll(ctx,
		module.Deps{Bus: bus, DataStore: store, Secrets: secrets, Sources: sources, Sinks: sinks},
		tracker.New(), engine.New(), orch,
	)
	if err != nil {
		t.Fatalf("mount modules: %v", err)
	}
	h := host.New(bus)
	if err := h.Run(ctx, mods...); err != nil {
		t.Fatalf("run host: %v", err)
	}
	defer func() { _ = h.Close() }()

	api := server.New(worker.Local(sources, sinks), store, orch, bus, server.WithSecrets(secrets))

	// 1. Create the source and sink Connections through the API. dsn is
	//    CONNECTION-scoped, so it belongs in the connection config.
	srcConn := mustCreateConnection(t, ctx, api, &ingestionv1.CreateConnectionRequest{
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE,
		Name:      "tpch-source",
		Connector: "postgres",
		Config:    testutil.MustStruct(t, map[string]any{"dsn": src.DSN()}),
	})
	sinkConn := mustCreateConnection(t, ctx, api, &ingestionv1.CreateConnectionRequest{
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK,
		Name:      "warehouse",
		Connector: "postgres",
		Config:    testutil.MustStruct(t, map[string]any{"dsn": dst.DSN()}),
	})

	// 2. Create a Pipeline referencing the connections. The sink node carries a
	//    PIPELINE overlay (schema, mode) — connection-scoped keys here would be
	//    rejected by the server.
	resources := []string{"region", "nation", "supplier"}
	nodes := []*ingestionv1.PipelineNode{
		{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: srcConn.GetId()},
		{
			Id: "dst", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: sinkConn.GetId(),
			Config: testutil.MustStruct(t, map[string]any{"schema": "public", "mode": "typed"}),
		},
	}
	var edges []*ingestionv1.PipelineEdge
	for _, r := range resources {
		edges = append(edges, &ingestionv1.PipelineEdge{
			FromNode:  "src",
			ToNode:    "dst",
			Resource:  r,
			ReadMode:  ingestionv1.ReadMode_READ_MODE_FULL,
			WriteMode: ingestionv1.WriteMode_WRITE_MODE_REPLACE,
		})
	}
	created, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{
		Name: "tpch-sync",
	}))
	if err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	pipelineID := created.Msg.GetPipeline().GetId()
	if _, err := api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
		PipelineId: pipelineID,
		Graph:      &ingestionv1.PipelineGraph{Nodes: nodes, Edges: edges},
	})); err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}

	// 3. Run the pipeline.
	runResp, err := api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{
		PipelineId:  pipelineID,
		ClientToken: "e2e",
	}))
	if err != nil {
		t.Fatalf("RunPipeline: %v", err)
	}
	if len(runResp.Msg.GetEdgeRuns()) == 0 {
		t.Fatal("RunPipeline produced no runs")
	}

	for _, er := range runResp.Msg.GetEdgeRuns() {
		run := er.GetRun().GetId()
		final := testutil.WaitForStatuses(t, ctx, store, "t1", filament.RunID(run),
			filament.RunCompleted, filament.RunFailed, filament.RunPartial)
		if final.Status != filament.RunCompleted {
			t.Fatalf("run %s status = %v, error = %q", run, final.Status, final.Error)
		}
	}

	// 4. Compare every value, not only cardinality. row_to_json preserves the
	// typed table's column order and JSON representation on both Postgres sides.
	primaryKeys := map[string]string{"region": "r_regionkey", "nation": "n_nationkey", "supplier": "s_suppkey"}
	columns := map[string][]string{
		"region":   {"r_regionkey", "r_name", "r_comment"},
		"nation":   {"n_nationkey", "n_name", "n_regionkey", "n_comment"},
		"supplier": {"s_suppkey", "s_name", "s_address", "s_nationkey", "s_phone", "s_acctbal", "s_comment"},
	}
	for _, table := range resources {
		want := testutil.PostgresJSONRows(t, ctx, src.Pool(), table, primaryKeys[table], columns[table])
		got := testutil.PostgresJSONRows(t, ctx, dst.Pool(), table, primaryKeys[table], columns[table])
		if !slices.Equal(got, want) {
			t.Fatalf("%s: sink rows differ from source\nsource=%v\nsink=%v", table, want, got)
		}
		if len(want) == 0 {
			t.Fatalf("%s: source seeded 0 rows — seed did not populate the table", table)
		}
	}
}

func mustCreateConnection(t *testing.T, ctx context.Context, api *server.Server, req *ingestionv1.CreateConnectionRequest) *ingestionv1.Connection {
	t.Helper()
	resp, err := api.CreateConnection(ctx, connect.NewRequest(req))
	if err != nil {
		t.Fatalf("CreateConnection(%s): %v", req.GetName(), err)
	}
	return resp.Msg.GetConnection()
}

type memorySecrets struct {
	mu     sync.RWMutex
	values map[string]secret.Secret
}

func newMemorySecrets() *memorySecrets {
	return &memorySecrets{values: make(map[string]secret.Secret)}
}

func (s *memorySecrets) Read(_ context.Context, ref string) (secret.Secret, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	value, ok := s.values[ref]
	if !ok {
		return secret.Secret{}, fmt.Errorf("secret %q: %w", ref, secret.ErrNotFound)
	}
	return value, nil
}

func (s *memorySecrets) Write(_ context.Context, ref string, value secret.Secret) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[ref] = value
	return nil
}

func (s *memorySecrets) Delete(_ context.Context, ref string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.values, ref)
	return nil
}

func (s *memorySecrets) Name() string { return "memory" }
