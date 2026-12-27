package server

import (
	"context"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/datastore/sqlite"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/worker"
)

type columnSourceCounts struct {
	configured atomic.Int32
	tornDown   atomic.Int32
}

type columnSource struct{ counts *columnSourceCounts }

func (s *columnSource) Spec() filament.ConnectorSpec   { return filament.ConnectorSpec{Name: "columns"} }
func (s *columnSource) Validate(filament.Config) error { return nil }
func (s *columnSource) Configure(context.Context, filament.Config) error {
	s.counts.configured.Add(1)
	return nil
}

func (s *columnSource) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return nil
}

func (s *columnSource) Teardown(context.Context) error {
	s.counts.tornDown.Add(1)
	return nil
}

func (s *columnSource) CursorColumns(_ context.Context, resource string) ([]filament.CursorColumn, error) {
	return []filament.CursorColumn{{
		SchemaField: filament.SchemaField{Name: resource + "_updated_at"},
		Eligible:    true, Configurable: true, SupportsLookback: true,
	}}, nil
}

// cursorOnlySource reports a full schema but names only its cursor, as a
// source with a declared watermark does.
type cursorOnlySource struct{ columnSource }

func (s *cursorOnlySource) Schema(_ context.Context, resource string) (filament.RecordSchema, error) {
	return filament.RecordSchema{Resource: resource, PrimaryKey: []string{"id"}, Fields: []filament.SchemaField{
		{Name: "id", Logical: filament.LogicalString},
		{Name: "email", Logical: filament.LogicalString, Nullable: true},
		{Name: resource + "_updated_at", Logical: filament.LogicalTimestamp},
	}}, nil
}

type catalogSource struct{ name, displayName, description string }

func (s *catalogSource) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{Name: s.name, DisplayName: s.displayName, Description: s.description}
}
func (s *catalogSource) Validate(filament.Config) error                   { return nil }
func (s *catalogSource) Configure(context.Context, filament.Config) error { return nil }
func (s *catalogSource) Extract(context.Context, filament.RecordSink, filament.ExtractOpts) error {
	return nil
}
func (s *catalogSource) Teardown(context.Context) error { return nil }

type liveProbeSink struct {
	probes *atomic.Int32
	err    error
}

func (s *liveProbeSink) Spec() filament.SinkSpec                      { return filament.SinkSpec{Name: "live-sink"} }
func (s *liveProbeSink) Open(context.Context, filament.RunSpec) error { return nil }
func (s *liveProbeSink) Apply(context.Context, *arrowbatch.Batch, filament.ApplyOptions) (filament.WriteReceipt, error) {
	return filament.WriteReceipt{}, nil
}
func (s *liveProbeSink) Commit(context.Context) error { return nil }
func (s *liveProbeSink) Abort(context.Context) error  { return nil }
func (s *liveProbeSink) Name() string                 { return "live-sink" }
func (s *liveProbeSink) TestConnection(context.Context, filament.Config) error {
	s.probes.Add(1)
	return s.err
}

func TestValidateConfigRunsLiveSinkProbe(t *testing.T) {
	probes := &atomic.Int32{}
	sinks := registry.NewSinks()
	sinks.Register("live-sink", func() filament.Sink {
		return &liveProbeSink{probes: probes, err: context.DeadlineExceeded}
	})
	api := New(worker.Local(registry.NewSources(), sinks), sqlite.NewMemory(), nil, nil)

	response, err := api.ValidateConfig(testCtx(), connect.NewRequest(&ingestionv1.ValidateConfigRequest{
		Connector: "live-sink",
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if response.Msg.GetValid() {
		t.Fatalf("response = %#v, want probe failure reported", response.Msg)
	}
	if got := probes.Load(); got != 1 {
		t.Fatalf("live probes = %d, want 1", got)
	}
}

func TestCanonicalizeDatabaseConnectionConfig(t *testing.T) {
	schema := filament.ConfigSchema{Fields: []filament.ConfigField{
		{Name: "connection_method", Type: filament.FieldEnum, Default: "fields", Scope: filament.ScopeConnection},
		{Name: "dsn", Type: filament.FieldSecret, Scope: filament.ScopeConnection, VisibleWhen: &filament.FieldCondition{Field: "connection_method", Values: []string{"url"}}},
		{Name: "host", Type: filament.FieldString, Scope: filament.ScopeConnection, VisibleWhen: &filament.FieldCondition{Field: "connection_method", Values: []string{"fields"}}},
		{Name: "password", Type: filament.FieldSecret, Scope: filament.ScopeConnection, VisibleWhen: &filament.FieldCondition{Field: "connection_method", Values: []string{"fields"}}},
	}}

	t.Run("legacy dsn infers url", func(t *testing.T) {
		cfg := map[string]any{"host": "stale"}
		refs := map[string]string{"dsn": "filament/tenant/connection/id/dsn/v1", "password": "filament/tenant/connection/id/password/v1"}
		canonicalizeConnectionConfig(schema, cfg, refs)
		if cfg["connection_method"] != "url" || cfg["host"] != nil || refs["password"] != "" {
			t.Fatalf("config = %#v, refs = %#v", cfg, refs)
		}
	})

	t.Run("new config defaults to fields", func(t *testing.T) {
		cfg := map[string]any{"host": "localhost", "dsn": "stale"}
		refs := map[string]string{}
		canonicalizeConnectionConfig(schema, cfg, refs)
		// A supplied DSN is a legacy URL configuration even without the selector.
		if cfg["connection_method"] != "url" {
			t.Fatalf("method = %v, want url", cfg["connection_method"])
		}
		cfg = map[string]any{"host": "localhost"}
		canonicalizeConnectionConfig(schema, cfg, refs)
		if cfg["connection_method"] != "fields" || cfg["host"] != "localhost" {
			t.Fatalf("config = %#v", cfg)
		}
	})

	t.Run("explicit fields removes dsn", func(t *testing.T) {
		cfg := map[string]any{"connection_method": "fields", "host": "localhost", "dsn": "stale"}
		refs := map[string]string{"dsn": "filament/tenant/connection/id/dsn/v1"}
		canonicalizeConnectionConfig(schema, cfg, refs)
		if cfg["dsn"] != nil || refs["dsn"] != "" {
			t.Fatalf("config = %#v, refs = %#v", cfg, refs)
		}
	})
}

// Clients may omit a controlling field and rely on its default, so the fields
// that default activates must survive with their secret refs.
func TestCanonicalizeKeepsFieldsActiveByDefault(t *testing.T) {
	schema := filament.ConfigSchema{Fields: []filament.ConfigField{
		{Name: "ingestion", Type: filament.FieldEnum, Default: "api", Scope: filament.ScopeConnection},
		{Name: "api_key", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: &filament.FieldCondition{Field: "ingestion", Values: []string{"api", "both"}}},
	}}
	const ref = "filament/tenant/connection/id/api_key/v1"
	for name, test := range map[string]struct {
		cfg  map[string]any
		kept bool
	}{
		"absent":   {cfg: map[string]any{}, kept: true},
		"blank":    {cfg: map[string]any{"ingestion": ""}, kept: true},
		"active":   {cfg: map[string]any{"ingestion": "both"}, kept: true},
		"inactive": {cfg: map[string]any{"ingestion": "webhooks"}},
	} {
		t.Run(name, func(t *testing.T) {
			// A missing required field is an error only while it is active.
			if err := validateConfigSchema(schema, filament.NewConfig(test.cfg)); (err != nil) != test.kept {
				t.Fatalf("validate without api_key = %v, want error %v", err, test.kept)
			}
			test.cfg["api_key"] = "value"
			refs := map[string]string{"api_key": ref}
			canonicalizeConnectionConfig(schema, test.cfg, refs)
			if (test.cfg["api_key"] == "value") != test.kept || (refs["api_key"] == ref) != test.kept {
				t.Fatalf("config = %#v, refs = %#v, want kept %v", test.cfg, refs, test.kept)
			}
		})
	}
}

func TestGetConnector(t *testing.T) {
	sources := registry.NewSources()
	sources.RegisterWithPreview("columns", true, func() filament.Source {
		return &columnSource{counts: &columnSourceCounts{}}
	})
	api := New(worker.Local(sources, registry.NewSinks()), sqlite.NewMemory(), nil, nil)

	response, err := api.GetConnector(context.Background(), connect.NewRequest(&ingestionv1.GetConnectorRequest{
		Connector: "columns",
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := response.Msg.GetConnector().GetName(); got != "columns" {
		t.Fatalf("connector name = %q, want %q", got, "columns")
	}
	if got := response.Msg.GetConnector().GetIsPreview(); got != true {
		t.Fatalf("connector preview = %v, want true", got)
	}

	_, err = api.GetConnector(context.Background(), connect.NewRequest(&ingestionv1.GetConnectorRequest{
		Connector: "missing",
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE,
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("unknown connector error = %v, want not found", err)
	}

	_, err = api.GetConnector(context.Background(), connect.NewRequest(&ingestionv1.GetConnectorRequest{
		Connector: "columns",
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("unspecified kind error = %v, want invalid argument", err)
	}
}

func TestListConnectorsIncludesConnectorPreview(t *testing.T) {
	sources := registry.NewSources()
	sources.RegisterWithPreview("columns", false, func() filament.Source {
		return &columnSource{counts: &columnSourceCounts{}}
	})
	api := New(worker.Local(sources, registry.NewSinks()), sqlite.NewMemory(), nil, nil)

	response, err := api.ListConnectors(context.Background(), connect.NewRequest(&ingestionv1.ListConnectorsRequest{
		Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(response.Msg.GetConnectors()); got != 1 {
		t.Fatalf("connectors = %d, want 1", got)
	}
	if got := response.Msg.GetConnectors()[0].GetIsPreview(); got != false {
		t.Fatalf("connector preview = %v, want false", got)
	}
}

func TestListConnectorsSearchSortAndPage(t *testing.T) {
	sources := registry.NewSources()
	for _, spec := range []catalogSource{
		{name: "alpha", displayName: "Alpha Warehouse", description: "loads orders"},
		{name: "zulu", displayName: "Zulu Warehouse", description: "loads customers"},
		{name: "other", displayName: "Other", description: "billing"},
	} {
		spec := spec
		sources.Register(spec.name, func() filament.Source { return &spec })
	}
	api := New(worker.Local(sources, registry.NewSinks()), sqlite.NewMemory(), nil, nil)

	response, err := api.ListConnectors(context.Background(), connect.NewRequest(&ingestionv1.ListConnectorsRequest{
		Kind:       ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE,
		Search:     "ware",
		Pagination: &ingestionv1.PaginationRequest{PageSize: 1},
		Sorting: &ingestionv1.SortingRequest{
			SortBy: ingestionv1.SortBy_SORT_BY_NAME, SortOrder: ingestionv1.SortOrder_SORT_ORDER_DESC,
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if response.Msg.GetPagination().GetTotal() != 2 || len(response.Msg.GetConnectors()) != 1 || response.Msg.GetConnectors()[0].GetName() != "zulu" {
		t.Fatalf("response = %+v", response.Msg)
	}
}

func TestSinkConnectorResponsesIncludePreview(t *testing.T) {
	sinks := registry.NewSinks()
	sinks.RegisterWithPreview("live-sink", true, func() filament.Sink {
		return &liveProbeSink{probes: &atomic.Int32{}}
	})
	api := New(worker.Local(registry.NewSources(), sinks), sqlite.NewMemory(), nil, nil)

	getResponse, err := api.GetConnector(context.Background(), connect.NewRequest(&ingestionv1.GetConnectorRequest{
		Connector: "live-sink",
		Kind:      ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := getResponse.Msg.GetConnector().GetIsPreview(); got != true {
		t.Fatalf("get connector preview = %v, want true", got)
	}

	listResponse, err := api.ListConnectors(context.Background(), connect.NewRequest(&ingestionv1.ListConnectorsRequest{
		Kind: ingestionv1.ConnectorKind_CONNECTOR_KIND_SINK,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(listResponse.Msg.GetConnectors()); got != 1 {
		t.Fatalf("connectors = %d, want 1", got)
	}
	if got := listResponse.Msg.GetConnectors()[0].GetIsPreview(); got != true {
		t.Fatalf("list connector preview = %v, want true", got)
	}
}

func TestGetResourceColumnsBatchesOneConfiguredSource(t *testing.T) {
	counts := &columnSourceCounts{}
	sources := registry.NewSources()
	sources.Register("columns", func() filament.Source { return &columnSource{counts: counts} })
	api := New(worker.Local(sources, registry.NewSinks()), sqlite.NewMemory(), nil, nil)

	response, err := api.GetResourceColumns(testCtx(), connect.NewRequest(&ingestionv1.GetResourceColumnsRequest{
		Connector: "columns",
		Resources: []string{"orders", "users"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := counts.configured.Load(); got != 1 {
		t.Fatalf("configured = %d, want 1", got)
	}
	if got := counts.tornDown.Load(); got != 1 {
		t.Fatalf("torn down = %d, want 1", got)
	}
	if got := len(response.Msg.GetResources()); got != 2 {
		t.Fatalf("resource groups = %d, want 2", got)
	}
	if response.Msg.GetResources()[0].GetColumns()[0].GetName() != "orders_updated_at" {
		t.Fatalf("first response = %#v", response.Msg.GetResources()[0])
	}
	column := response.Msg.GetResources()[0].GetColumns()[0]
	if !column.GetIsConfigurable() || !column.GetSupportsLookback() {
		t.Fatalf("cursor capabilities did not round trip: %#v", column)
	}
}

func TestGetResourceColumnsListsSchemaColumnsBesideTheCursor(t *testing.T) {
	sources := registry.NewSources()
	sources.Register("columns", func() filament.Source {
		return &cursorOnlySource{columnSource{counts: &columnSourceCounts{}}}
	})
	api := New(worker.Local(sources, registry.NewSinks()), sqlite.NewMemory(), nil, nil)

	response, err := api.GetResourceColumns(testCtx(), connect.NewRequest(&ingestionv1.GetResourceColumnsRequest{
		Connector: "columns",
		Resources: []string{"orders"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	columns := response.Msg.GetResources()[0].GetColumns()
	if len(columns) != 3 {
		t.Fatalf("columns = %d, want 3: %#v", len(columns), columns)
	}
	id, email, cursor := columns[0], columns[1], columns[2]
	if id.GetName() != "id" || !id.GetIsPrimaryKey() || id.GetIsCursorEligible() {
		t.Fatalf("id = %#v", id)
	}
	if email.GetName() != "email" || email.GetIsPrimaryKey() || email.GetIsCursorEligible() {
		t.Fatalf("email = %#v", email)
	}
	if cursor.GetName() != "orders_updated_at" || !cursor.GetIsCursorEligible() || !cursor.GetSupportsLookback() {
		t.Fatalf("cursor = %#v", cursor)
	}
}

type managedColumnSource struct{ columnSource }

func (s *managedColumnSource) ManagedIncremental(resource string) bool { return resource == "exports" }

func (s *managedColumnSource) CursorColumns(ctx context.Context, resource string) ([]filament.CursorColumn, error) {
	if resource == "exports" || resource == "full_only" {
		return nil, nil
	}
	return s.columnSource.CursorColumns(ctx, resource)
}

func TestResourceColumnsDistinguishesManagedIncrementalFromMissingCursor(t *testing.T) {
	sources := registry.NewSources()
	sources.Register("managed-columns", func() filament.Source { return &managedColumnSource{columnSource{counts: &columnSourceCounts{}}} })
	api := New(worker.Local(sources, registry.NewSinks()), sqlite.NewMemory(), nil, nil)
	response, err := api.GetResourceColumns(testCtx(), connect.NewRequest(&ingestionv1.GetResourceColumnsRequest{
		Connector: "managed-columns", Resources: []string{"exports", "orders", "full_only"},
	}))
	if err != nil {
		t.Fatal(err)
	}
	resources := response.Msg.GetResources()
	if len(resources) != 3 {
		t.Fatalf("resources: %v", resources)
	}
	if !resources[0].GetManagedIncremental() || len(resources[0].GetColumns()) != 0 {
		t.Fatalf("managed export: %v", resources[0])
	}
	if resources[1].GetManagedIncremental() || len(resources[1].GetColumns()) != 1 {
		t.Fatalf("timestamp cursor: %v", resources[1])
	}
	if resources[2].GetManagedIncremental() || len(resources[2].GetColumns()) != 0 {
		t.Fatalf("full-only: %v", resources[2])
	}
}

func (*liveProbeSink) Begin(context.Context) error { return nil }
func (*liveProbeSink) Close(context.Context) error { return nil }
