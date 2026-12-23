//go:build e2e

package server_test

import (
	"testing"

	"connectrpc.com/connect"

	"github.com/galaxy-io/modules/identity"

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

	"github.com/galaxy-io/filament/worker"
)

func TestSchemaResolution(t *testing.T) {
	ctx := identity.WithTenant(t.Context(), "t1")
	src := gxtc.Postgres(t)
	dst := gxtc.Postgres(t)
	if _, err := src.Pool().Exec(ctx, "CREATE TABLE orders (id integer primary key, label varchar(12)); CREATE TABLE orders_q1 (id integer primary key); CREATE TABLE invoices (id integer primary key); CREATE TABLE invoices_q1(id integer primary key); CREATE TABLE invoices_q2(id integer primary key)"); err != nil {
		t.Fatal(err)
	}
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

	api := server.New(worker.Local(sources, sinks), store, orch, bus, server.WithSecrets(secrets), server.WithDefaultTenant("t1"))

	// 1. Create the source and sink Connections through the API. dsn is
	//    CONNECTION-scoped, so it belongs in the connection config.
	srcConn := mustCreateConnection(t, ctx, api, &ingestionv1.CreateConnectionRequest{
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE,
		Name:      "sales",
		Connector: "postgres",
		Config:    testutil.MustStruct(t, map[string]any{"dsn": src.DSN()}),
	})
	sinkConn := mustCreateConnection(t, ctx, api, &ingestionv1.CreateConnectionRequest{
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK,
		Name:      "warehouse",
		Connector: "postgres",
		Config:    testutil.MustStruct(t, map[string]any{"dsn": dst.DSN()}),
	})

	nodes := []*ingestionv1.PipelineNode{
		{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: srcConn.Id},
		{Id: "dst", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: sinkConn.Id, Config: testutil.MustStruct(t, map[string]any{"schema": "public", "schema_evolution": "safe_widen"})},
	}
	graph := &ingestionv1.PipelineGraph{Nodes: nodes}
	for _, name := range []string{"orders", "invoices"} {
		graph.Edges = append(graph.Edges, &ingestionv1.PipelineEdge{FromNode: "src", ToNode: "dst", Resource: name, IncludePattern: name + "_*", ReviewMatches: name == "invoices", ReadMode: ingestionv1.ReadMode_READ_MODE_FULL, WriteMode: ingestionv1.WriteMode_WRITE_MODE_REPLACE})
	}
	created, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "Sales warehouse"}))
	if err != nil {
		t.Fatal(err)
	}
	pipelineID := created.Msg.Pipeline.Id
	version, err := api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{PipelineId: pipelineID, Graph: graph}))
	if err != nil {
		t.Fatal(err)
	}
	var observed string
	for _, token := range []string{"first", "second"} {
		if token == "second" {
			if _, err := src.Pool().Exec(ctx, "ALTER TABLE orders ALTER COLUMN label TYPE varchar(48); CREATE TABLE orders_q2(id integer primary key)"); err != nil {
				t.Fatal(err)
			}
			preview, err := api.ValidatePipeline(ctx, connect.NewRequest(&ingestionv1.ValidatePipelineRequest{Graph: &ingestionv1.PipelineGraph{Nodes: nodes, Edges: graph.Edges[:1]}, PreviewSchema: true}))
			if err != nil || len(preview.Msg.Edges) != 1 || len(preview.Msg.Edges[0].SchemaPreview) != 1 {
				t.Fatalf("preview %v, %v", preview, err)
			}
		}
		result, err := api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{PipelineId: pipelineID, ClientToken: token}))
		if err != nil {
			t.Fatal(err)
		}
		run := result.Msg.EdgeRuns[0].Run.Id
		observed = run
		final := testutil.WaitForStatuses(t, ctx, store, "t1", filament.RunID(run), filament.RunCompleted, filament.RunFailed, filament.RunPartial)
		if final.Status != filament.RunCompleted {
			t.Fatalf("terminal %v %v", final.Status, final.Error)
		}
		detail, err := api.GetRun(ctx, connect.NewRequest(&ingestionv1.GetRunRequest{RunId: run, IncludeSchemaHistory: true}))
		if err != nil {
			t.Fatal(err)
		}
		history := map[string]*ingestionv1.SchemaRevision{}
		for _, r := range detail.Msg.Snapshot.SchemaHistory {
			history[r.Resource] = r
		}
		if history["invoices_q1"].GetOutcome() != "pending approval" || history["orders_q1"].GetOutcome() != "prepared" {
			t.Fatalf("history %v", history)
		}
		if token == "second" && (history["orders_q2"].GetOutcome() != "prepared" || len(history["orders"].GetChanges()) < 2) {
			t.Fatalf("changes %v", history)
		}
		var exists bool
		if err := dst.Pool().QueryRow(ctx, "SELECT to_regclass('public.invoices_q1') IS NOT NULL").Scan(&exists); err != nil || exists {
			t.Fatalf("unapproved table %t, %v", exists, err)
		}
	}
	assertReviews := func(want string, count int) {
		t.Helper()
		list, err := api.ListSchemaReviews(ctx, connect.NewRequest(&ingestionv1.ListSchemaReviewsRequest{PipelineId: pipelineID, PendingOnly: true}))
		if err != nil || len(list.Msg.Reviews) != count {
			t.Fatalf("pending reviews %v %v", list, err)
		}
		result, err := api.GetRun(ctx, connect.NewRequest(&ingestionv1.GetRunRequest{RunId: observed, IncludeSchemaHistory: true}))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, r := range result.Msg.Snapshot.SchemaHistory {
			if r.Outcome == "pending approval" {
				got[r.Resource] = r.ReviewState
			}
		}
		other := "ignored"
		if count > 0 {
			other = "pending"
		}
		if got["invoices_q1"] != want || got["invoices_q2"] != other {
			t.Fatalf("historical review states %v, want %s and %s", got, want, other)
		}
	}
	assertReviews("pending", 2)
	graph.Edges[1].IgnoredTables = []string{"invoices_q2"}
	graph.Edges = append(graph.Edges, &ingestionv1.PipelineEdge{FromNode: "src", ToNode: "dst", Resource: "invoices_q1", ReadMode: ingestionv1.ReadMode_READ_MODE_FULL, WriteMode: ingestionv1.WriteMode_WRITE_MODE_REPLACE})
	if _, err := api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{PipelineId: pipelineID, Graph: graph, ExpectedVersionId: version.Msg.Version.Id})); err != nil {
		t.Fatal(err)
	}
	assertReviews("approved", 0)
	next, err := api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{PipelineId: pipelineID, ClientToken: "after-review"}))
	if err != nil {
		t.Fatal(err)
	}
	final := testutil.WaitForStatuses(t, ctx, store, "t1", filament.RunID(next.Msg.EdgeRuns[0].Run.Id), filament.RunCompleted, filament.RunFailed, filament.RunPartial)
	if final.Status != filament.RunCompleted {
		t.Fatal(final.Error)
	}
	assertReviews("applied", 0)
	var ok bool
	if err := dst.Pool().QueryRow(ctx, "SELECT to_regclass('public.invoices_q1') IS NOT NULL AND to_regclass('public.invoices_q2') IS NULL").Scan(&ok); err != nil || !ok {
		t.Fatalf("wrong tables copied %v", err)
	}
}
