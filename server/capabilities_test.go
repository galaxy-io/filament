package server

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/galaxy-io/modules/identity"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/worker"
)

// leverSource declares the full grid plus CDC and answers replication from
// the "replication" config value. "orders" has a primary key and an
// auto-detectable cursor; "audit" has neither.
type leverSource struct{}

func (leverSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{
		Name: "leversource",
		SourcePolicies: filament.SourcePolicies(
			filament.IngestionFullReplace,
			filament.IngestionFullUpsert,
			filament.IngestionFullAppend,
			filament.IngestionIncrementalAppend,
			filament.IngestionIncrementalUpsert,
			filament.IngestionCDCMerge,
		),
		Resources: filament.ResourceCapabilities{Discoverable: true},
	}
}

func (leverSource) Validate(filament.Config) error                   { return nil }
func (leverSource) Configure(context.Context, filament.Config) error { return nil }
func (leverSource) Teardown(context.Context) error                   { return nil }

func (leverSource) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return nil
}

func (leverSource) Discover(context.Context, filament.DiscoverOpts) (filament.DiscoverResult, error) {
	return filament.DiscoverResult{Resources: []filament.Resource{
		{Name: "orders", Selectable: true, PrimaryKey: []string{"id"}},
		{Name: "customers", Selectable: true, PrimaryKey: []string{"id"}},
		{Name: "audit", Selectable: true},
	}}, nil
}

func (leverSource) Schema(_ context.Context, resource string) (filament.RecordSchema, error) {
	if resource == "orders" || resource == "customers" {
		return filament.RecordSchema{Resource: resource, PrimaryKey: []string{"id"}, Fields: []filament.SchemaField{
			{Name: "id", Logical: filament.LogicalInt64},
			{Name: "email", Logical: filament.LogicalString, Nullable: true},
			{Name: "created_at", Logical: filament.LogicalTimestamp},
		}}, nil
	}
	return filament.RecordSchema{Resource: resource}, nil
}

func (leverSource) CursorColumns(_ context.Context, resource string) ([]filament.CursorColumn, error) {
	if resource != "orders" {
		return nil, nil
	}
	return []filament.CursorColumn{{
		SchemaField: filament.SchemaField{Name: "updated_at"},
		Eligible:    true, Recommended: true, Rank: 1,
	}}, nil
}

type leverSink struct{}

func (leverSink) Spec() filament.SinkSpec {
	return filament.SinkSpec{
		Name: "leversink",
		Capabilities: filament.SinkCapabilities{
			WritePolicies: filament.WriteCapabilities(
				filament.IngestionFullReplace,
				filament.IngestionFullUpsert,
				filament.IngestionFullAppend,
				filament.IngestionIncrementalAppend,
				filament.IngestionIncrementalUpsert,
				filament.IngestionCDCMerge,
				filament.IngestionCDCAppend,
			),
		},
	}
}

func (leverSink) Open(context.Context, filament.RunSpec) error { return nil }
func (leverSink) Commit(context.Context) error                 { return nil }
func (leverSink) Abort(context.Context) error                  { return nil }
func (leverSink) Name() string                                 { return "leversink" }

func (leverSink) Apply(context.Context, *arrowbatch.Batch, filament.ApplyOptions) (filament.WriteReceipt, error) {
	return filament.WriteReceipt{}, nil
}

// appendSink cannot upsert, like the object store sinks.
type appendSink struct{ leverSink }

func (appendSink) Spec() filament.SinkSpec {
	return filament.SinkSpec{
		Name: "appendsink",
		Capabilities: filament.SinkCapabilities{
			WritePolicies: filament.WriteCapabilities(
				filament.IngestionFullAppend,
				filament.IngestionFullReplace,
				filament.IngestionCDCAppend,
			),
		},
	}
}

// testCtx scopes a handler call to the default tenant the way the auth
// interceptor would.
func testCtx() context.Context {
	return identity.WithTenant(context.Background(), string(filament.DefaultTenantID))
}

// leverAPI builds a server with one standard source connection, one CDC
// source connection, and one sink connection.
func leverAPI(t *testing.T) (*Server, map[string]string) {
	t.Helper()
	sources := registry.NewSources()
	sources.Register("leversource", func() filament.Source { return leverSource{} })
	sinks := registry.NewSinks()
	sinks.Register("leversink", func() filament.Sink { return leverSink{} })
	sinks.Register("strictsink", func() filament.Sink { return strictSink{} })
	sinks.Register("appendsink", func() filament.Sink { return appendSink{} })
	api := New(worker.Local(sources, sinks), sqlite.NewMemory(), nil, nil)

	create := func(kind ingestionv1.ConnectorKind, name, connector string, config map[string]any) string {
		var cfg *structpb.Struct
		if config != nil {
			var err error
			cfg, err = structpb.NewStruct(config)
			if err != nil {
				t.Fatal(err)
			}
		}
		resp, err := api.CreateConnection(testCtx(), connect.NewRequest(&ingestionv1.CreateConnectionRequest{
			Kind: kind, Name: name, Connector: connector, Config: cfg,
		}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.GetConnection().GetId()
	}

	return api, map[string]string{
		"standard": create(ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, "standard", "leversource", nil),
		"cdc":      create(ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, "cdc", "leversource", map[string]any{"replication": "cdc"}),
		"sink":     create(ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, "sink", "leversink", nil),
		"append":   create(ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, "append", "appendsink", nil),
	}
}

func TestConnectionReportsEffectiveReplication(t *testing.T) {
	api, ids := leverAPI(t)
	for name, want := range map[string]ingestionv1.ReplicationMode{
		"standard": ingestionv1.ReplicationMode_REPLICATION_MODE_STANDARD,
		"cdc":      ingestionv1.ReplicationMode_REPLICATION_MODE_CDC,
		"sink":     ingestionv1.ReplicationMode_REPLICATION_MODE_UNSPECIFIED,
	} {
		resp, err := api.GetConnection(testCtx(), connect.NewRequest(&ingestionv1.GetConnectionRequest{Id: ids[name]}))
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.Msg.GetConnection().GetReplication(); got != want {
			t.Fatalf("%s replication = %v, want %v", name, got, want)
		}
	}

	resp, err := api.GetConnection(testCtx(), connect.NewRequest(&ingestionv1.GetConnectionRequest{Id: ids["cdc"]}))
	if err != nil {
		t.Fatal(err)
	}
	resp.Msg.Connection.Config, err = structpb.NewStruct(map[string]any{"replication": "standard"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = api.UpdateConnection(testCtx(), connect.NewRequest(&ingestionv1.UpdateConnectionRequest{Connection: resp.Msg.Connection}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("changing replication mode: got %v, want invalid argument", err)
	}
}

func TestValidatePipelineLevers(t *testing.T) {
	api, ids := leverAPI(t)
	validate := func(sourceConn string, edge *ingestionv1.PipelineEdge) *ingestionv1.ValidatePipelineResponse {
		edge.FromNode, edge.ToNode = "src", "snk"
		resp, err := api.ValidatePipeline(testCtx(), connect.NewRequest(&ingestionv1.ValidatePipelineRequest{
			Graph: &ingestionv1.PipelineGraph{
				Nodes: []*ingestionv1.PipelineNode{
					{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: sourceConn},
					{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
				},
				Edges: []*ingestionv1.PipelineEdge{edge},
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg
	}
	byResource := func(ev *ingestionv1.EdgeValidation, name string) *ingestionv1.ResourceValidation {
		for _, rv := range ev.GetResources() {
			if rv.GetResource() == name {
				return rv
			}
		}
		t.Fatalf("resource %q missing from breakdown", name)
		return nil
	}

	t.Run("default edge is Full Upsert with keyless append", func(t *testing.T) {
		resp := validate(ids["standard"], &ingestionv1.PipelineEdge{})
		if !resp.GetValid() {
			t.Fatalf("valid = false: %v", resp)
		}
		ev := resp.GetEdges()[0]
		if ev.GetEffectiveReadMode() != ingestionv1.ReadMode_READ_MODE_FULL || ev.GetEffectiveWriteMode() != ingestionv1.WriteMode_WRITE_MODE_UPSERT {
			t.Fatalf("effective modes = %v/%v", ev.GetEffectiveReadMode(), ev.GetEffectiveWriteMode())
		}
		requirements := byResource(ev, "audit").GetRequirements()
		if len(requirements) != 1 || requirements[0].GetBlocking() || !requirements[0].GetSatisfied() {
			t.Fatalf("keyless append fallback not reported: %v", requirements)
		}
		if got := ev.GetSupportedWriteModes(); len(got) != 3 {
			t.Fatalf("write modes = %v", got)
		}
		if got := byResource(ev, "orders").GetSupportedReadModes(); len(got) != 2 {
			t.Fatalf("orders read modes = %v, want Full and Incremental", got)
		}
		if got := byResource(ev, "audit").GetSupportedReadModes(); len(got) != 1 || got[0] != ingestionv1.ReadMode_READ_MODE_FULL {
			t.Fatalf("audit read modes = %v, want Full", got)
		}
	})

	t.Run("Incremental blocks only where cursor and key do not qualify", func(t *testing.T) {
		resp := validate(ids["standard"], &ingestionv1.PipelineEdge{
			ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
			WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT,
		})
		if resp.GetValid() {
			t.Fatal("valid = true, want blocked by audit")
		}
		ev := resp.GetEdges()[0]
		if ev.GetEffectiveReadMode() != ingestionv1.ReadMode_READ_MODE_INCREMENTAL || ev.GetEffectiveWriteMode() != ingestionv1.WriteMode_WRITE_MODE_UPSERT {
			t.Fatalf("effective modes = %v/%v", ev.GetEffectiveReadMode(), ev.GetEffectiveWriteMode())
		}
		orders := byResource(ev, "orders")
		for _, req := range orders.GetRequirements() {
			if req.GetBlocking() {
				t.Fatalf("orders should be advisory only: %v", req)
			}
		}
		blocking := 0
		for _, req := range byResource(ev, "audit").GetRequirements() {
			if req.GetBlocking() {
				blocking++
			}
		}
		if blocking != 1 {
			t.Fatalf("audit blocking requirements = %d, want cursor only", blocking)
		}
	})

	t.Run("Incremental scoped to a qualifying table is valid", func(t *testing.T) {
		resp := validate(ids["standard"], &ingestionv1.PipelineEdge{
			Resource:  "orders",
			ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
			WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT,
		})
		if !resp.GetValid() {
			t.Fatalf("valid = false: %v", resp)
		}
	})

	t.Run("Incremental Append remains independently selectable", func(t *testing.T) {
		resp := validate(ids["standard"], &ingestionv1.PipelineEdge{
			Resource:  "orders",
			ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
			WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND,
		})
		if !resp.GetValid() {
			t.Fatalf("valid = false: %v", resp)
		}
		ev := resp.GetEdges()[0]
		if ev.GetEffectiveReadMode() != ingestionv1.ReadMode_READ_MODE_INCREMENTAL || ev.GetEffectiveWriteMode() != ingestionv1.WriteMode_WRITE_MODE_APPEND {
			t.Fatalf("effective modes = %v/%v", ev.GetEffectiveReadMode(), ev.GetEffectiveWriteMode())
		}
		for _, requirement := range byResource(ev, "orders").GetRequirements() {
			if requirement.GetKind() == ingestionv1.RequirementKind_REQUIREMENT_KIND_PRIMARY_KEY {
				t.Fatalf("append should not require a primary key: %v", requirement)
			}
		}
	})

	t.Run("CDC connection defaults to Append", func(t *testing.T) {
		resp := validate(ids["cdc"], &ingestionv1.PipelineEdge{})
		ev := resp.GetEdges()[0]
		if ev.GetReplication() != ingestionv1.ReplicationMode_REPLICATION_MODE_CDC {
			t.Fatalf("replication = %v", ev.GetReplication())
		}
		if got := byResource(ev, "orders").GetSupportedReadModes(); len(got) != 0 {
			t.Fatalf("CDC read modes = %v, want none", got)
		}
		if ev.GetEffectiveWriteMode() != ingestionv1.WriteMode_WRITE_MODE_APPEND {
			t.Fatalf("CDC write mode = %v, want Append", ev.GetEffectiveWriteMode())
		}
		if got := ev.GetSupportedWriteModes(); len(got) != 2 || got[0] != ingestionv1.WriteMode_WRITE_MODE_APPEND || got[1] != ingestionv1.WriteMode_WRITE_MODE_MERGE {
			t.Fatalf("CDC write modes = %v, want Append and Merge", got)
		}
		if resp.GetValid() {
			t.Fatal("valid = true, want blocked by audit's missing primary key")
		}
	})
}

func TestValidatePipelineDefaultsToAppendWithoutUpsert(t *testing.T) {
	api, ids := leverAPI(t)
	resp, err := api.ValidatePipeline(testCtx(), connect.NewRequest(&ingestionv1.ValidatePipelineRequest{
		Graph: &ingestionv1.PipelineGraph{
			Nodes: []*ingestionv1.PipelineNode{
				{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["standard"]},
				{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["append"]},
			},
			Edges: []*ingestionv1.PipelineEdge{{FromNode: "src", ToNode: "snk", Resource: "orders"}},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Msg.GetValid() {
		t.Fatalf("valid = false: %v", resp.Msg)
	}
	if got := resp.Msg.GetEdges()[0].GetEffectiveWriteMode(); got != ingestionv1.WriteMode_WRITE_MODE_APPEND {
		t.Fatalf("effective write mode = %v, want append", got)
	}
}

func TestValidatePipelineRejectsMixedCDCWriteModes(t *testing.T) {
	api, ids := leverAPI(t)
	resp, err := api.ValidatePipeline(testCtx(), connect.NewRequest(&ingestionv1.ValidatePipelineRequest{
		Graph: &ingestionv1.PipelineGraph{
			Nodes: []*ingestionv1.PipelineNode{
				{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["cdc"]},
				{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
			},
			Edges: []*ingestionv1.PipelineEdge{
				{FromNode: "src", ToNode: "snk", Resource: "orders", WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND},
				{FromNode: "src", ToNode: "snk", Resource: "audit", WriteMode: ingestionv1.WriteMode_WRITE_MODE_MERGE},
			},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetValid() {
		t.Fatal("valid = true, want conflicting route write modes rejected")
	}
	last := resp.Msg.GetEdges()[1]
	if len(last.GetErrors()) == 0 || last.GetErrors()[len(last.GetErrors())-1].GetField() != "write_mode" {
		t.Fatalf("route conflict error = %v", last.GetErrors())
	}
}

func TestValidatePipelineRejectsConflictingAllResourcesWriteModes(t *testing.T) {
	api, ids := leverAPI(t)
	resp, err := api.ValidatePipeline(testCtx(), connect.NewRequest(&ingestionv1.ValidatePipelineRequest{
		Graph: &ingestionv1.PipelineGraph{
			Nodes: []*ingestionv1.PipelineNode{
				{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["standard"]},
				{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
			},
			Edges: []*ingestionv1.PipelineEdge{
				{FromNode: "src", ToNode: "snk", ReadMode: ingestionv1.ReadMode_READ_MODE_FULL, WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND},
				{FromNode: "src", ToNode: "snk", ReadMode: ingestionv1.ReadMode_READ_MODE_FULL, WriteMode: ingestionv1.WriteMode_WRITE_MODE_UPSERT},
			},
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.GetValid() {
		t.Fatal("valid = true, want conflicting all-resources write modes rejected")
	}
	last := resp.Msg.GetEdges()[1]
	if len(last.GetErrors()) == 0 || last.GetErrors()[len(last.GetErrors())-1].GetField() != "write_mode" {
		t.Fatalf("write mode conflict error = %v", last.GetErrors())
	}
}

func TestNormalizeEdgeModes(t *testing.T) {
	api, ids := leverAPI(t)
	nodes := func(sourceConn string) []*ingestionv1.PipelineNode {
		return []*ingestionv1.PipelineNode{
			{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: sourceConn},
			{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
		}
	}

	edge := &ingestionv1.PipelineEdge{FromNode: "src", ToNode: "snk"}
	if err := api.normalizeEdgeModes(testCtx(), filament.DefaultTenantID, nodes(ids["standard"]), []*ingestionv1.PipelineEdge{edge}); err != nil {
		t.Fatal(err)
	}
	if edge.GetReadMode() != ingestionv1.ReadMode_READ_MODE_FULL || edge.GetWriteMode() != ingestionv1.WriteMode_WRITE_MODE_UPSERT {
		t.Fatalf("default modes = %v/%v", edge.GetReadMode(), edge.GetWriteMode())
	}

	edge = &ingestionv1.PipelineEdge{
		FromNode: "src", ToNode: "snk",
		ReadMode:  ingestionv1.ReadMode_READ_MODE_INCREMENTAL,
		WriteMode: ingestionv1.WriteMode_WRITE_MODE_APPEND,
	}
	if err := api.normalizeEdgeModes(testCtx(), filament.DefaultTenantID, nodes(ids["standard"]), []*ingestionv1.PipelineEdge{edge}); err != nil {
		t.Fatal(err)
	}
	if edge.GetReadMode() != ingestionv1.ReadMode_READ_MODE_INCREMENTAL || edge.GetWriteMode() != ingestionv1.WriteMode_WRITE_MODE_APPEND {
		t.Fatalf("modes = %v/%v", edge.GetReadMode(), edge.GetWriteMode())
	}

	edge = &ingestionv1.PipelineEdge{FromNode: "src", ToNode: "snk"}
	if err := api.normalizeEdgeModes(testCtx(), filament.DefaultTenantID, nodes(ids["cdc"]), []*ingestionv1.PipelineEdge{edge}); err != nil {
		t.Fatal(err)
	}
	if edge.GetReadMode() != ingestionv1.ReadMode_READ_MODE_UNSPECIFIED || edge.GetWriteMode() != ingestionv1.WriteMode_WRITE_MODE_APPEND {
		t.Fatalf("CDC modes = %v/%v", edge.GetReadMode(), edge.GetWriteMode())
	}

	edge = &ingestionv1.PipelineEdge{
		FromNode: "src", ToNode: "snk",
		ReadMode: ingestionv1.ReadMode_READ_MODE_FULL,
	}
	if err := api.normalizeEdgeModes(testCtx(), filament.DefaultTenantID, nodes(ids["cdc"]), []*ingestionv1.PipelineEdge{edge}); err == nil {
		t.Fatal("CDC must reject a read mode")
	}

	appendNodes := nodes(ids["standard"])
	appendNodes[1].ConnectionId = ids["append"]
	edge = &ingestionv1.PipelineEdge{FromNode: "src", ToNode: "snk"}
	if err := api.normalizeEdgeModes(testCtx(), filament.DefaultTenantID, appendNodes, []*ingestionv1.PipelineEdge{edge}); err != nil {
		t.Fatal(err)
	}
	if edge.GetWriteMode() != ingestionv1.WriteMode_WRITE_MODE_APPEND {
		t.Fatalf("default write mode on a sink without upsert = %v, want append", edge.GetWriteMode())
	}

	edge = &ingestionv1.PipelineEdge{
		FromNode: "src", ToNode: "snk",
		ReadMode: ingestionv1.ReadMode(99),
	}
	if err := api.normalizeEdgeModes(testCtx(), filament.DefaultTenantID, nodes(ids["standard"]), []*ingestionv1.PipelineEdge{edge}); err == nil {
		t.Fatal("unknown read mode must be rejected")
	}
}

// A transform is compiled against the live source schema during validation,
// with each issue keyed by its definition path.
func TestValidatePipelineCompilesTransforms(t *testing.T) {
	api, ids := leverAPI(t)
	validate := func(steps []any) *ingestionv1.ValidatePipelineResponse {
		transform, err := structpb.NewStruct(map[string]any{
			"version":   1,
			"resources": map[string]any{"orders": map[string]any{"steps": steps}},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := api.ValidatePipeline(testCtx(), connect.NewRequest(&ingestionv1.ValidatePipelineRequest{
			Graph: &ingestionv1.PipelineGraph{
				Nodes: []*ingestionv1.PipelineNode{
					{Id: "src", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE, ConnectionId: ids["standard"]},
					{Id: "snk", Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK, ConnectionId: ids["sink"]},
				},
				Edges: []*ingestionv1.PipelineEdge{{FromNode: "src", ToNode: "snk", Resource: "orders", Transform: transform}},
			},
		}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg
	}

	if resp := validate([]any{map[string]any{"compute": map[string]any{"shout": map[string]any{"upper": []any{map[string]any{"col": "email"}}}}}}); !resp.GetValid() {
		t.Fatalf("valid = false: %v", resp.GetEdges()[0].GetErrors())
	}

	resp := validate([]any{map[string]any{"compute": map[string]any{"shout": map[string]any{"upper": []any{map[string]any{"col": "missing"}}}}}})
	if resp.GetValid() {
		t.Fatal("valid = true, want a transform issue")
	}
	errs := resp.GetEdges()[0].GetErrors()
	if len(errs) != 1 || errs[0].GetField() != `resources["orders"].steps[0].compute["shout"].upper[0]` {
		t.Fatalf("errors = %v", errs)
	}
}

type managedLeverSource struct{ leverSource }

func (managedLeverSource) ManagedIncremental(resource string) bool { return resource == "orders" }
func (managedLeverSource) CursorColumns(context.Context, string) ([]filament.CursorColumn, error) {
	return nil, nil
}

func TestManagedIncrementalNeedsNoCursorColumn(t *testing.T) {
	sources := registry.NewSources()
	sources.Register("managedlever", func() filament.Source { return managedLeverSource{} })
	server := &Server{worker: worker.Local(sources, registry.NewSinks())}
	edge := &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders"}
	probes := newNodeInspections(server, []*ingestionv1.PipelineEdge{edge})
	ev := &ingestionv1.EdgeValidation{}
	server.resourceBreakdown(context.Background(), edge, &ingestionv1.PipelineNode{Id: "src"}, filament.Connection{Connector: "managedlever"}, leverSink{}.Spec(), filament.IngestionIncrementalUpsert, []ingestionv1.ReadMode{ingestionv1.ReadMode_READ_MODE_FULL, ingestionv1.ReadMode_READ_MODE_INCREMENTAL}, probes, ev)
	if len(ev.Resources) != 1 {
		t.Fatal(ev)
	}
	resource := ev.Resources[0]
	if len(resource.SupportedReadModes) != 2 || len(resource.Requirements) != 1 || !resource.Requirements[0].Satisfied || resource.Requirements[0].Blocking || len(resource.Requirements[0].Candidates) != 0 {
		t.Fatalf("managed state validation = %v", resource)
	}
}

func (leverSink) Begin(context.Context) error { return nil }
func (leverSink) Close(context.Context) error { return nil }

// columnLeverSource advertises column selection over the lever fixture.
type columnLeverSource struct{ leverSource }

func (columnLeverSource) Spec() filament.ConnectorSpec {
	spec := leverSource{}.Spec()
	spec.Resources.SelectableColumns = true
	return spec
}

func TestValidateEdgeColumnsChecksSchemaKeysAndCursor(t *testing.T) {
	sources := registry.NewSources()
	sources.Register("leversource", func() filament.Source { return leverSource{} })
	sources.Register("columnlever", func() filament.Source { return columnLeverSource{} })
	server := &Server{worker: worker.Local(sources, registry.NewSinks())}
	from := &ingestionv1.PipelineNode{Id: "src"}
	validate := func(connector string, edge *ingestionv1.PipelineEdge, needsCursor ...bool) []string {
		t.Helper()
		spec, err := server.worker.SourceSpec(context.Background(), connector)
		if err != nil {
			t.Fatal(err)
		}
		ev := &ingestionv1.EdgeValidation{}
		validateEdgeColumns(context.Background(), edge, from, filament.Connection{Connector: connector}, spec, len(needsCursor) > 0 && needsCursor[0], newNodeInspections(server, []*ingestionv1.PipelineEdge{edge}), ev)
		var messages []string
		for _, e := range ev.Errors {
			messages = append(messages, e.GetField()+": "+e.GetMessage())
		}
		return messages
	}
	selection := func(columns ...string) []*ingestionv1.ResourceColumnSelection {
		return []*ingestionv1.ResourceColumnSelection{{Resource: "orders", Columns: columns}}
	}

	if errs := validate("columnlever", &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Columns: selection("id", "email")}); len(errs) != 0 {
		t.Fatalf("valid selection: %v", errs)
	}
	if errs := validate("leversource", &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Columns: selection("id")}); len(errs) != 1 {
		t.Fatalf("unsupported source: %v", errs)
	}
	if errs := validate("columnlever", &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Columns: selection("id", "nope")}); len(errs) != 1 {
		t.Fatalf("unknown column: %v", errs)
	}
	if errs := validate("columnlever", &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Columns: selection("email")}); len(errs) != 1 {
		t.Fatalf("dropped primary key: %v", errs)
	}
	withCursor := &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Columns: selection("id"), Cursors: []*ingestionv1.ResourceCursorConfig{{Resource: "orders", Field: "created_at"}}}
	if errs := validate("columnlever", withCursor); len(errs) != 1 {
		t.Fatalf("dropped cursor: %v", errs)
	}
	autoCursor := &ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Columns: selection("id")}
	if errs := validate("columnlever", autoCursor, true); len(errs) != 1 {
		t.Fatalf("incremental read must keep the auto-detected cursor: %v", errs)
	}
	if errs := validate("columnlever", autoCursor, false); len(errs) != 0 {
		t.Fatalf("a full read needs no cursor: %v", errs)
	}
}

// partitionLeverSource partitions "orders" over the lever fixture.
type partitionLeverSource struct{ leverSource }

func (partitionLeverSource) Partitions(_ context.Context, resource string) ([]string, error) {
	if resource != "orders" {
		return nil, nil
	}
	return []string{"orders_2026_10", "orders_2026_11"}, nil
}

func (partitionLeverSource) SelectPartitions(map[string][]string) error { return nil }

func TestValidateEdgePartitionsChecksLivePartitions(t *testing.T) {
	sources := registry.NewSources()
	sources.Register("partitionlever", func() filament.Source { return partitionLeverSource{} })
	server := &Server{worker: worker.Local(sources, registry.NewSinks())}
	from := &ingestionv1.PipelineNode{Id: "src"}
	validate := func(edge *ingestionv1.PipelineEdge, incremental bool) []string {
		t.Helper()
		ev := &ingestionv1.EdgeValidation{}
		validateEdgePartitions(context.Background(), edge, from, filament.Connection{Connector: "partitionlever"}, incremental, newNodeInspections(server, []*ingestionv1.PipelineEdge{edge}), ev)
		var messages []string
		for _, e := range ev.Errors {
			messages = append(messages, e.GetField()+": "+e.GetMessage())
		}
		return messages
	}
	selection := func(resource string, partitions ...string) []*ingestionv1.ResourcePartitionSelection {
		return []*ingestionv1.ResourcePartitionSelection{{Resource: resource, Partitions: partitions}}
	}

	if errs := validate(&ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Partitions: selection("orders", "orders_2026_11")}, false); len(errs) != 0 {
		t.Fatalf("valid selection: %v", errs)
	}
	if errs := validate(&ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Partitions: selection("orders", "orders_2026_12")}, false); len(errs) != 1 {
		t.Fatalf("unknown partition: %v", errs)
	}
	if errs := validate(&ingestionv1.PipelineEdge{FromNode: "src", Resource: "customers", Partitions: selection("customers", "customers_1")}, false); len(errs) != 1 {
		t.Fatalf("unpartitioned resource: %v", errs)
	}
	if errs := validate(&ingestionv1.PipelineEdge{FromNode: "src", Resource: "orders", Partitions: selection("orders", "orders_2026_11")}, true); len(errs) != 1 {
		t.Fatalf("an incremental read must reject a partition selection: %v", errs)
	}
	duplicate := append(selection("orders", "orders_2026_11"), selection("orders", "orders_2026_11")...)
	if errs := validate(&ingestionv1.PipelineEdge{FromNode: "src", Partitions: duplicate}, false); len(errs) != 1 {
		t.Fatalf("a duplicate resource must fail like version creation does: %v", errs)
	}
}

func TestEdgeColumnsNarrowTransformInput(t *testing.T) {
	schema, _ := leverSource{}.Schema(context.Background(), "orders")
	edge := &ingestionv1.PipelineEdge{Resource: "orders", Columns: []*ingestionv1.ResourceColumnSelection{{Resource: "orders", Columns: []string{"id"}}}}
	narrowed := rowmodel.InputFor(schema, edgeColumns(edge, "orders"), false)
	if len(narrowed.Fields) != 1 || narrowed.Fields[0].Name != "id" || len(schema.Fields) != 3 {
		t.Fatalf("narrowed = %v, original = %v", narrowed.Fields, schema.Fields)
	}
	if same := rowmodel.InputFor(schema, edgeColumns(edge, "audit"), false); len(same.Fields) != 3 {
		t.Fatalf("unselected resource must keep its schema: %v", same.Fields)
	}
}
