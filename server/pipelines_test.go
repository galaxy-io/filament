package server

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/galaxy-io/modules/identity"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/internal/runs"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/worker"
)

func TestCreatePipelinePersistsDefaultWorkerConfiguration(t *testing.T) {
	ctx := testCtx()
	store := sqlite.NewMemory()
	api := New(worker.Local(registry.NewSources(), registry.NewSinks()), store, nil, nil)

	res, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "defaults"}))
	if err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	want := defaultWorkerConfiguration()
	if want.NodeSelector == nil || want.Tolerations == nil || want.Annotations == nil {
		t.Fatalf("default worker configuration must include empty node selector, tolerations and annotations: %+v", want)
	}
	if got := res.Msg.GetPipeline().GetWorkerConfiguration(); !proto.Equal(got, want) {
		t.Fatalf("response worker configuration = %+v, want %+v", got, want)
	}
	stored, err := store.LoadPipeline(ctx, filament.DefaultTenantID, res.Msg.GetPipeline().GetId())
	if err != nil {
		t.Fatalf("LoadPipeline: %v", err)
	}
	if got := stored.GetWorkerConfiguration(); !proto.Equal(got, want) {
		t.Fatalf("stored worker configuration = %+v, want %+v", got, want)
	}
}

func TestCreatePipelineMergesWorkerConfigurationWithDefaults(t *testing.T) {
	ctx := testCtx()
	store := sqlite.NewMemory()
	api := New(worker.Local(registry.NewSources(), registry.NewSinks()), store, nil, nil)

	res, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{
		Name: "partial worker configuration",
		WorkerConfiguration: &ingestionv1.WorkerConfiguration{
			Resources:    &ingestionv1.WorkerResources{Requests: map[string]string{"cpu": "750m"}},
			NodeSelector: map[string]string{"pool": "batch"},
			Tolerations:  []*ingestionv1.WorkerToleration{{Key: "dedicated", Value: "batch"}},
			Annotations:  map[string]string{"karpenter.sh/do-not-disrupt": "true"},
		},
	}))
	if err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}

	got := res.Msg.GetPipeline().GetWorkerConfiguration()
	if got.GetResources().GetRequests()["cpu"] != "750m" || got.GetResources().GetRequests()["memory"] != "256Mi" {
		t.Fatalf("merged requests = %v, want cpu override and default memory", got.GetResources().GetRequests())
	}
	if !proto.Equal(got, &ingestionv1.WorkerConfiguration{
		Resources: &ingestionv1.WorkerResources{
			Requests: map[string]string{"cpu": "750m", "memory": "256Mi"},
			Limits:   map[string]string{"cpu": "1000m", "memory": "512Mi"},
		},
		NodeSelector: map[string]string{"pool": "batch"},
		Tolerations:  []*ingestionv1.WorkerToleration{{Key: "dedicated", Value: "batch"}},
		Annotations:  map[string]string{"karpenter.sh/do-not-disrupt": "true"},
	}) {
		t.Fatalf("merged worker configuration = %+v", got)
	}
	stored, err := store.LoadPipeline(ctx, filament.DefaultTenantID, res.Msg.GetPipeline().GetId())
	if err != nil {
		t.Fatalf("LoadPipeline: %v", err)
	}
	if !proto.Equal(stored.GetWorkerConfiguration(), got) {
		t.Fatalf("stored worker configuration = %+v, want %+v", stored.GetWorkerConfiguration(), got)
	}
}

func TestPipelineResourceFailureSettingPersistsAndCanBeCleared(t *testing.T) {
	ctx := testCtx()
	store := sqlite.NewMemory()
	defer func() { _ = store.Close() }()
	api := New(worker.Local(registry.NewSources(), registry.NewSinks()), store, nil, nil)
	created, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{
		Name: "partial runs",
	}))
	if err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	id := created.Msg.GetPipeline().GetId()
	stored, err := store.LoadPipeline(ctx, filament.DefaultTenantID, id)
	if err != nil || stored.GetFailOnError() {
		t.Fatalf("saved setting = %v, error = %v", stored, err)
	}
	for _, want := range []bool{true, false} {
		updated, err := api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{
			PipelineId: id, Name: "partial runs", FailOnError: proto.Bool(want),
		}))
		if err != nil {
			t.Fatalf("set fail_on_error=%v: %v", want, err)
		}
		if got := updated.Msg.GetPipeline().GetFailOnError(); got != want {
			t.Fatalf("response fail_on_error=%v, want %v", got, want)
		}
		stored, err = store.LoadPipeline(ctx, filament.DefaultTenantID, id)
		if err != nil || stored.GetFailOnError() != want {
			t.Fatalf("load after setting fail_on_error=%v: %v, %v", want, stored, err)
		}
	}
}

// TestGetPipelineIncludesDeleted covers the soft-delete read path: a deleted
// pipeline stays readable by id — with its versions and deleted_at — while
// running it is refused.
func TestGetPipelineIncludesDeleted(t *testing.T) {
	ctx := testCtx()
	store := sqlite.NewMemory()
	api := New(worker.Local(registry.NewSources(), registry.NewSinks()), store, nil, nil)

	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "pipe-1", TenantId: string(filament.DefaultTenantID), Name: "doomed"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	if _, err := store.CreatePipelineVersion(ctx, filament.DefaultTenantID, "pipe-1", &ingestionv1.PipelineVersion{}); err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}
	if err := store.DeletePipeline(ctx, filament.DefaultTenantID, "pipe-1"); err != nil {
		t.Fatalf("DeletePipeline: %v", err)
	}

	res, err := api.GetPipeline(ctx, connect.NewRequest(&ingestionv1.GetPipelineRequest{Id: "pipe-1", IncludeVersions: true}))
	if err != nil {
		t.Fatalf("GetPipeline after delete: %v", err)
	}
	if res.Msg.GetPipeline().GetDeletedAt() == 0 {
		t.Fatalf("expected deleted_at set, got %+v", res.Msg.GetPipeline())
	}
	stamp, ok := strings.CutPrefix(res.Msg.GetPipeline().GetName(), "doomed__deleted__")
	if !ok {
		t.Fatalf("expected delete stamp on the name, got %q", res.Msg.GetPipeline().GetName())
	}
	stampedAt, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		t.Fatalf("delete stamp %q is not RFC3339: %v", stamp, err)
	}
	if stampedAt.UnixMilli() != res.Msg.GetPipeline().GetDeletedAt() {
		t.Fatalf("delete stamp %d disagrees with deleted_at %d", stampedAt.UnixMilli(), res.Msg.GetPipeline().GetDeletedAt())
	}
	if len(res.Msg.GetPipeline().GetVersions()) != 1 || res.Msg.GetPipeline().GetCurrentVersion() == nil {
		t.Fatalf("expected version history kept, got %+v", res.Msg)
	}

	_, err = api.RunPipeline(ctx, connect.NewRequest(&ingestionv1.RunPipelineRequest{PipelineId: "pipe-1"}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expected FailedPrecondition running a deleted pipeline, got %v", err)
	}
}

// TestDeletePipelineDropsScheduledRuns covers the reap ordering: the store
// delete cascades the schedule row away, so the schedule id must be captured
// before the delete or the pending pre-created runs are orphaned.
func TestDeletePipelineDropsScheduledRuns(t *testing.T) {
	ctx := testCtx()
	store := sqlite.NewMemory()
	api := New(worker.Local(registry.NewSources(), registry.NewSinks()), store, nil, nil)

	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{Id: "pipe-1", TenantId: string(filament.DefaultTenantID), Name: "scheduled"}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	fire := time.Now().Add(time.Hour)
	if err := store.SaveSchedule(ctx, filament.ScheduleState{
		ID:       "sched-1",
		Spec:     filament.ScheduleSpec{Tenant: filament.DefaultTenantID, Name: "scheduled", PipelineID: "pipe-1", Cron: "0 * * * *", Timezone: "UTC", Enabled: true},
		Enabled:  true,
		NextFire: &fire,
	}); err != nil {
		t.Fatalf("SaveSchedule: %v", err)
	}
	if _, err := runs.Schedule(ctx, store, filament.RunRequest{Tenant: filament.DefaultTenantID, PipelineID: "pipe-1", IdempotencyKey: "occ-1", ScheduleID: "sched-1", ScheduledFor: fire}); err != nil {
		t.Fatalf("Schedule: %v", err)
	}

	if _, err := api.DeletePipeline(ctx, connect.NewRequest(&ingestionv1.DeletePipelineRequest{Id: "pipe-1"})); err != nil {
		t.Fatalf("DeletePipeline: %v", err)
	}

	pending, _, err := store.ListRuns(ctx, filament.RunFilter{Schedule: "sched-1", Status: []filament.RunStatus{filament.RunScheduled}})
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("expected pending scheduled runs reaped on pipeline delete, got %d", len(pending))
	}
}

func TestUpdatePipelineUsesExplicitMutableFields(t *testing.T) {
	ctx := testCtx()
	store := sqlite.NewMemory()
	api := New(worker.Local(registry.NewSources(), registry.NewSinks()), store, nil, nil)
	if _, err := store.CreatePipeline(ctx, &ingestionv1.Pipeline{
		Id: "pipe-1", TenantId: string(filament.DefaultTenantID), Name: "old", Description: "old description",
		WorkerConfiguration: &ingestionv1.WorkerConfiguration{Resources: &ingestionv1.WorkerResources{Requests: map[string]string{"cpu": "250m"}}},
	}); err != nil {
		t.Fatalf("CreatePipeline: %v", err)
	}
	version, err := store.CreatePipelineVersion(ctx, filament.DefaultTenantID, "pipe-1", &ingestionv1.PipelineVersion{Graph: &ingestionv1.PipelineGraph{}})
	if err != nil {
		t.Fatalf("CreatePipelineVersion: %v", err)
	}

	res, err := api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{
		PipelineId: "pipe-1", Name: "new", Description: "new description",
		WorkerConfiguration: &ingestionv1.WorkerConfiguration{Resources: &ingestionv1.WorkerResources{Requests: map[string]string{"cpu": "500m"}}},
	}))
	if err != nil {
		t.Fatalf("UpdatePipeline: %v", err)
	}
	if got := res.Msg.GetPipeline(); got.GetName() != "new" || got.GetDescription() != "new description" {
		t.Fatalf("updated pipeline = %+v", got)
	} else if got.GetWorkerConfiguration().GetResources().GetRequests()["cpu"] != "500m" {
		t.Fatalf("worker configuration = %+v, want cpu request 500m", got.GetWorkerConfiguration())
	} else if got.GetCurrentVersion().GetId() != version.GetId() {
		t.Fatalf("current version = %q, want %q", got.GetCurrentVersion().GetId(), version.GetId())
	}

	_, err = api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("missing pipeline_id error = %v, want invalid argument", err)
	}
}

func TestValidateCursorConfigs(t *testing.T) {
	valid := []*ingestionv1.PipelineEdge{{
		Resource: "users",
		ReadMode: ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
		Cursors:  []*ingestionv1.ResourceCursorConfig{{Resource: "users", Field: "updated_at", LookbackSeconds: 300}},
	}}
	if err := validateCursorConfigs(valid); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		edge *ingestionv1.PipelineEdge
	}{
		{"Full", &ingestionv1.PipelineEdge{Resource: "users", ReadMode: ingestionv1.ReadMode_READ_MODE_FULL, Cursors: valid[0].Cursors}},
		{"missing resource", &ingestionv1.PipelineEdge{ReadMode: ingestionv1.ReadMode_READ_MODE_INCREMENTAL, Cursors: []*ingestionv1.ResourceCursorConfig{{Field: "updated_at"}}}},
		{"wrong resource", &ingestionv1.PipelineEdge{Resource: "users", ReadMode: ingestionv1.ReadMode_READ_MODE_INCREMENTAL, Cursors: []*ingestionv1.ResourceCursorConfig{{Resource: "orders", Field: "updated_at"}}}},
		{"missing field", &ingestionv1.PipelineEdge{Resource: "users", ReadMode: ingestionv1.ReadMode_READ_MODE_INCREMENTAL, Cursors: []*ingestionv1.ResourceCursorConfig{{Resource: "users"}}}},
		{"negative lookback", &ingestionv1.PipelineEdge{Resource: "users", ReadMode: ingestionv1.ReadMode_READ_MODE_INCREMENTAL, Cursors: []*ingestionv1.ResourceCursorConfig{{Resource: "users", Field: "updated_at", LookbackSeconds: -1}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateCursorConfigs([]*ingestionv1.PipelineEdge{tt.edge}); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestCreatePipelineVersionRejectsResourceRequirements(t *testing.T) {
	ctx := testCtx()
	api, ids := leverAPI(t)
	pipelineResp, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "validated"}))
	if err != nil {
		t.Fatal(err)
	}
	pipelineID := pipelineResp.Msg.GetPipeline().GetId()
	nodes := []*ingestionv1.PipelineNode{
		{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["standard"]},
		{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
	}

	_, err = api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
		PipelineId: pipelineID,
		Graph: &ingestionv1.PipelineGraph{
			Nodes: nodes,
			Edges: []*ingestionv1.PipelineEdge{{
				FromNode: "src", ToNode: "snk", Resource: "audit",
				ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
				WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT,
			}},
		},
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid Incremental resource: got %v, want invalid argument", err)
	}

	_, err = api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
		PipelineId: pipelineID,
		Graph: &ingestionv1.PipelineGraph{
			Nodes: nodes,
			Edges: []*ingestionv1.PipelineEdge{{
				FromNode: "src", ToNode: "snk", Resource: "orders",
				ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
				WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT,
			}},
		},
	}))
	if err != nil {
		t.Fatalf("valid Incremental resource: %v", err)
	}
}

// A graph in CreatePipeline is the pipeline's first version. A graph that
// fails validation stores nothing, so no empty pipeline is left behind.
func TestCreatePipelineWithAGraph(t *testing.T) {
	ctx := identity.WithCaller(testCtx(), identity.Caller{ID: "creator", Tenant: string(filament.DefaultTenantID)})
	api, ids := leverAPI(t)
	graph := func(resource string) *ingestionv1.PipelineGraph {
		return &ingestionv1.PipelineGraph{
			Nodes: []*ingestionv1.PipelineNode{
				{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["standard"]},
				{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
			},
			Edges: []*ingestionv1.PipelineEdge{{
				FromNode: "src", ToNode: "snk", Resource: resource,
				ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
				WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT,
			}},
		}
	}

	if _, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "bad", Graph: graph("audit")})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("an invalid graph: %v, want invalid argument", err)
	}
	invalidPattern := graph("orders")
	invalidPattern.Edges[0].IncludePattern = "orders**"
	if _, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "bad pattern", Graph: invalidPattern})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid pattern on creation: %v, want invalid argument", err)
	}
	listed, err := api.ListPipelines(ctx, connect.NewRequest(&ingestionv1.ListPipelinesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(listed.Msg.GetPipelines()); n != 0 {
		t.Fatalf("%d pipelines stored after an invalid graph, want 0", n)
	}

	created, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "orders", Graph: graph("orders")}))
	if err != nil {
		t.Fatal(err)
	}
	if created.Msg.GetPipeline().GetCurrentVersion() == nil {
		t.Error("CreatePipeline did not return the version it saved")
	}
	_, err = api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
		PipelineId: created.Msg.GetPipeline().GetId(), Graph: invalidPattern,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid pattern on version save: %v, want invalid argument", err)
	}
	_, err = api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
		PipelineId: created.Msg.GetPipeline().GetId(), Graph: graph("orders"), ExpectedVersionId: "stale",
	}))
	if connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("stale version: %v, want aborted", err)
	}
	versions, err := api.ListPipelineVersions(ctx, connect.NewRequest(&ingestionv1.ListPipelineVersionsRequest{PipelineId: created.Msg.GetPipeline().GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	if v := versions.Msg.GetVersions(); len(v) != 1 || len(v[0].GetGraph().GetEdges()) != 1 {
		t.Errorf("versions = %v, want the graph as the first", v)
	} else if got := v[0].GetCreatedByUserId(); got != "creator" {
		t.Errorf("first version creator = %q, want creator", got)
	}
}

// strictSink requires a pipeline-scoped field with no default.
type strictSink struct{ leverSink }

func (strictSink) Spec() filament.SinkSpec {
	spec := leverSink{}.Spec()
	spec.Name = "strictsink"
	spec.Config = filament.ConfigSchema{Fields: []filament.ConfigField{
		{Name: "stream", Type: filament.FieldString, Required: true, Scope: filament.ScopePipeline},
		{Name: "schema", Type: filament.FieldString, Required: true, Default: "public", Scope: filament.ScopePipeline},
	}}
	return spec
}

func TestCreatePipelineVersionRequiresPipelineScopedFields(t *testing.T) {
	ctx := testCtx()
	api, ids := leverAPI(t)
	created, err := api.CreateConnection(ctx, connect.NewRequest(&ingestionv1.CreateConnectionRequest{Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, Name: "strict", Connector: "strictsink"}))
	if err != nil {
		t.Fatal(err)
	}
	pipelineResp, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "strict"}))
	if err != nil {
		t.Fatal(err)
	}
	version := func(config map[string]any) error {
		var cfg *structpb.Struct
		if config != nil {
			cfg, err = structpb.NewStruct(config)
			if err != nil {
				t.Fatal(err)
			}
		}
		_, err := api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
			PipelineId: pipelineResp.Msg.GetPipeline().GetId(),
			Graph: &ingestionv1.PipelineGraph{
				Nodes: []*ingestionv1.PipelineNode{
					{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["standard"]},
					{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: created.Msg.GetConnection().GetId(), Config: cfg},
				},
				Edges: []*ingestionv1.PipelineEdge{{FromNode: "src", ToNode: "snk", Resource: "orders", ReadMode: ingestionv1.ReadMode_READ_MODE_FULL, WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND}},
			},
		}))
		return err
	}
	err = version(nil)
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "stream is required") {
		t.Fatalf("missing required pipeline field accepted: %v", err)
	}
	// A required field with a default is filled at run time and never blocks.
	if err := version(map[string]any{"stream": "EVENTS"}); err != nil {
		t.Fatalf("declared required field rejected: %v", err)
	}
}

func TestCreatePipelineVersionAcceptsPerResourceWriteModes(t *testing.T) {
	ctx := testCtx()
	api, ids := leverAPI(t)
	pipelineResp, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "mixed"}))
	if err != nil {
		t.Fatal(err)
	}
	pipelineID := pipelineResp.Msg.GetPipeline().GetId()
	version := func(source string, edges ...*ingestionv1.PipelineEdge) error {
		_, err := api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
			PipelineId: pipelineID,
			Graph: &ingestionv1.PipelineGraph{
				Nodes: []*ingestionv1.PipelineNode{
					{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids[source]},
					{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
				},
				Edges: edges,
			},
		}))
		return err
	}

	err = version("standard",
		&ingestionv1.PipelineEdge{
			FromNode: "src", ToNode: "snk", Resource: "orders",
			ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
			WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT,
			Cursors:   []*ingestionv1.ResourceCursorConfig{{Resource: "orders", Field: "updated_at"}},
		},
		&ingestionv1.PipelineEdge{
			FromNode: "src", ToNode: "snk", Resource: "audit",
			ReadMode:  ingestionv1.ReadMode_READ_MODE_FULL,
			WriteMode: ingestionv1.WriteMode_WRITE_MODE_REPLACE,
		},
	)
	if err != nil {
		t.Fatalf("mixed write modes on a standard route: %v", err)
	}
	runs, err := api.compiler.Compile(ctx, filament.DefaultTenantID, pipelineID, "token", compile.RunOptionOverrides{}, "", filament.WorkerConfiguration{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]filament.IngestionType{"orders": filament.IngestionIncrementalUpsert, "audit": filament.IngestionFullReplace}
	if len(runs) != 1 || !maps.Equal(runs[0].Submission.Request.IngestionTypes, want) {
		t.Fatalf("compiled runs = %+v, want one run with %v", runs, want)
	}

	err = version("cdc",
		&ingestionv1.PipelineEdge{FromNode: "src", ToNode: "snk", Resource: "orders", WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND},
		&ingestionv1.PipelineEdge{FromNode: "src", ToNode: "snk", Resource: "audit", WriteMode: ingestionv1.WriteMode_WRITE_MODE_MERGE},
	)
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "same write mode") {
		t.Fatalf("mixed write modes on a CDC route: got %v, want invalid argument", err)
	}
}

func TestCompileRunsASubsetOfResources(t *testing.T) {
	ctx := testCtx()
	api, ids := leverAPI(t)
	pipelineResp, err := api.CreatePipeline(ctx, connect.NewRequest(&ingestionv1.CreatePipelineRequest{Name: "subset"}))
	if err != nil {
		t.Fatal(err)
	}
	pipelineID := pipelineResp.Msg.GetPipeline().GetId()
	version := func(source string) {
		t.Helper()
		_, err := api.CreatePipelineVersion(ctx, connect.NewRequest(&ingestionv1.CreatePipelineVersionRequest{
			PipelineId: pipelineID,
			Graph: &ingestionv1.PipelineGraph{
				Nodes: []*ingestionv1.PipelineNode{
					{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids[source]},
					{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
				},
				Edges: []*ingestionv1.PipelineEdge{
					{FromNode: "src", ToNode: "snk", Resource: "orders", WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND},
					{FromNode: "src", ToNode: "snk", Resource: "customers", WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND},
				},
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
	}
	compileSubset := func(resources, resync []string) ([]compile.CompiledRun, error) {
		return api.compiler.Compile(ctx, filament.DefaultTenantID, pipelineID, "token", runOptionsFromProto(nil), "", filament.WorkerConfiguration{}, resources, resync)
	}

	version("standard")
	runs, err := compileSubset([]string{"orders"}, []string{"orders"})
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || !slices.Equal(runs[0].Submission.Request.Resources, []string{"orders"}) || !slices.Equal(runs[0].Submission.Request.Resync, []string{"orders"}) {
		t.Fatalf("compiled runs = %+v, want one run of orders", runs)
	}
	if _, err := compileSubset([]string{"orders"}, []string{"customers"}); !errors.Is(err, compile.ErrInvalid) {
		t.Fatalf("resync outside the subset: got %v, want invalid", err)
	}
	runs, err = compileSubset(nil, nil)
	if err != nil || len(runs) != 1 || !runs[0].Submission.Request.Options.IsolateResourceFailures {
		t.Fatalf("new pipeline should isolate by default: runs = %+v, error = %v", runs, err)
	}
	if runs[0].Submission.Request.Options.DisableConformance {
		t.Fatalf("new pipeline should conform by default: %+v", runs[0].Submission.Request.Options)
	}
	if _, err := api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{
		PipelineId: pipelineID, Name: "subset", DisableConformance: proto.Bool(true),
	})); err != nil {
		t.Fatal(err)
	}
	runs, err = compileSubset(nil, nil)
	if err != nil || len(runs) != 1 || !runs[0].Submission.Request.Options.DisableConformance || !runs[0].Submission.Request.Options.IsolateResourceFailures {
		t.Fatalf("compiled disable-conformance setting: runs = %+v, error = %v", runs, err)
	}
	if _, err := api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{
		PipelineId: pipelineID, Name: "subset", FailOnError: proto.Bool(true),
	})); err != nil {
		t.Fatal(err)
	}
	runs, err = compileSubset(nil, nil)
	if err != nil || len(runs) != 1 || runs[0].Submission.Request.Options.IsolateResourceFailures {
		t.Fatalf("compiled fail-on-error setting: runs = %+v, error = %v", runs, err)
	}
	runs, err = api.compiler.Compile(ctx, filament.DefaultTenantID, pipelineID, "override", runOptionsFromProto(&ingestionv1.RunOptions{
		FailOnError: proto.Bool(false),
	}), "", filament.WorkerConfiguration{}, nil, nil)
	if err != nil || len(runs) != 1 || !runs[0].Submission.Request.Options.IsolateResourceFailures {
		t.Fatalf("compiled false override: runs = %+v, error = %v", runs, err)
	}
	if _, err := api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{
		PipelineId: pipelineID, Name: "subset", FailOnError: proto.Bool(false),
	})); err != nil {
		t.Fatal(err)
	}

	version("cdc")
	if _, err := compileSubset([]string{"orders"}, nil); !errors.Is(err, compile.ErrInvalid) {
		t.Fatalf("part of a change-stream route: got %v, want invalid", err)
	}
	cdcRuns, err := compileSubset([]string{"customers", "orders"}, nil)
	if err != nil {
		t.Fatalf("every resource of a change-stream route: %v", err)
	}
	if len(cdcRuns) != 1 || cdcRuns[0].Submission.Request.Options.IsolateResourceFailures {
		t.Fatalf("change stream route must fail on error: %+v", cdcRuns)
	}
	if _, err := api.UpdatePipeline(ctx, connect.NewRequest(&ingestionv1.UpdatePipelineRequest{
		PipelineId: pipelineID, Name: "subset", FailOnError: proto.Bool(false),
	})); err != nil {
		t.Fatalf("change stream failure setting: %v", err)
	}
}

func TestValidateColumnSelections(t *testing.T) {
	valid := []*ingestionv1.PipelineEdge{{
		Resource: "users",
		Columns:  []*ingestionv1.ResourceColumnSelection{{Resource: "users", Columns: []string{"id", "email"}}},
	}}
	if err := validateColumnSelections(valid); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		edge *ingestionv1.PipelineEdge
	}{
		{"missing resource", &ingestionv1.PipelineEdge{Columns: []*ingestionv1.ResourceColumnSelection{{Columns: []string{"id"}}}}},
		{"wrong resource", &ingestionv1.PipelineEdge{Resource: "users", Columns: []*ingestionv1.ResourceColumnSelection{{Resource: "orders", Columns: []string{"id"}}}}},
		{"duplicate resource", &ingestionv1.PipelineEdge{Columns: []*ingestionv1.ResourceColumnSelection{{Resource: "users", Columns: []string{"id"}}, {Resource: "users", Columns: []string{"id"}}}}},
		{"no columns", &ingestionv1.PipelineEdge{Resource: "users", Columns: []*ingestionv1.ResourceColumnSelection{{Resource: "users"}}}},
		{"empty column", &ingestionv1.PipelineEdge{Resource: "users", Columns: []*ingestionv1.ResourceColumnSelection{{Resource: "users", Columns: []string{"id", ""}}}}},
		{"repeated column", &ingestionv1.PipelineEdge{Resource: "users", Columns: []*ingestionv1.ResourceColumnSelection{{Resource: "users", Columns: []string{"id", "id"}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateColumnSelections([]*ingestionv1.PipelineEdge{tt.edge}); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestValidateSelectionsRejectConflictsAcrossARoute(t *testing.T) {
	columns := func(names ...string) []*ingestionv1.ResourceColumnSelection {
		return []*ingestionv1.ResourceColumnSelection{{Resource: "orders", Columns: names}}
	}
	partitions := func(names ...string) []*ingestionv1.ResourcePartitionSelection {
		return []*ingestionv1.ResourcePartitionSelection{{Resource: "orders", Partitions: names}}
	}
	if err := validateColumnSelections([]*ingestionv1.PipelineEdge{
		{FromNode: "src", ToNode: "snk", Columns: columns("id", "email")},
		{FromNode: "src", ToNode: "snk", Resource: "orders", Columns: columns("email", "id")},
		{FromNode: "src", ToNode: "other", Resource: "orders", Columns: columns("id")},
	}); err != nil {
		t.Fatalf("the same columns in another order, or on another route, must not conflict: %v", err)
	}
	if err := validateColumnSelections([]*ingestionv1.PipelineEdge{
		{FromNode: "src", ToNode: "snk", Columns: columns("id", "email")},
		{FromNode: "src", ToNode: "snk", Resource: "orders", Columns: columns("id")},
	}); err == nil {
		t.Fatal("conflicting column selections on one route must fail")
	}
	if err := validatePartitionSelections([]*ingestionv1.PipelineEdge{
		{FromNode: "src", ToNode: "snk", Partitions: partitions("orders_2026_10")},
		{FromNode: "src", ToNode: "snk", Resource: "orders", Partitions: partitions("orders_2026_11")},
	}); err == nil {
		t.Fatal("conflicting partition selections on one route must fail")
	}
}
