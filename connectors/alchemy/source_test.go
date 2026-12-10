package alchemy

import (
	"context"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/identity"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/transform"
)

var search = transform.FunctionRef{ID: "fn_search", Version: 3}

func searchContract() transform.Contract {
	return transform.Contract{
		Input: arrow.NewSchema([]arrow.Field{
			{Name: "search", Type: arrow.BinaryTypes.String},
			{Name: "limit", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		}, nil),
		Output: arrow.NewSchema([]arrow.Field{
			{Name: "url", Type: arrow.BinaryTypes.String},
			{Name: "score", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		}, nil),
	}
}

// fakeFunctions answers with contract and returns one row per requested limit.
type fakeFunctions struct {
	contract transform.Contract
	tenants  []filament.TenantID
	resolved []transform.FunctionRef
	inputs   []string
}

func (f *fakeFunctions) Describe(_ context.Context, tenant filament.TenantID, id string) (transform.Function, error) {
	f.tenants = append(f.tenants, tenant)
	return transform.Function{ID: id, Name: "web-search", Version: search.Version}, nil
}

func (f *fakeFunctions) Resolve(_ context.Context, tenant filament.TenantID, refs []transform.FunctionRef) transform.Contracts {
	f.tenants = append(f.tenants, tenant)
	f.resolved = append(f.resolved, refs...)
	return transform.ContractMap{refs[0]: f.contract}
}

func (f *fakeFunctions) Invoke(_ context.Context, tenant filament.TenantID, _ transform.Call, in arrow.RecordBatch) (transform.Result, error) {
	f.tenants = append(f.tenants, tenant)
	query := in.Column(0).(*array.String).Value(0)
	limit := in.Column(1).(*array.Int64)
	rows := 2
	if !limit.IsNull(0) {
		rows = int(limit.Value(0))
	}
	f.inputs = append(f.inputs, query)
	urls := array.NewStringBuilder(memory.DefaultAllocator)
	scores := array.NewFloat64Builder(memory.DefaultAllocator)
	defer urls.Release()
	defer scores.Release()
	for i := range rows {
		urls.Append(query + "/" + string(rune('a'+i)))
		if i == 0 {
			scores.AppendNull()
			continue
		}
		scores.Append(float64(i))
	}
	urlCol, scoreCol := urls.NewArray(), scores.NewArray()
	defer urlCol.Release()
	defer scoreCol.Release()
	return transform.Result{Record: array.NewRecordBatch(f.contract.Output, []arrow.Array{urlCol, scoreCol}, int64(rows))}, nil
}

// rowLog is an inlet that records the rows written to each resource as text.
type rowLog struct {
	schemas map[string]rowmodel.Schema
	rows    map[string][]string
}

func (l *rowLog) Builder(resource string, _ int, schema rowmodel.Schema) (arrowbatch.RowWriter, error) {
	l.schemas[resource] = schema
	return &rowLogWriter{log: l, resource: resource}, nil
}

type rowLogWriter struct {
	arrowbatch.RowWriter
	log      *rowLog
	resource string
	row      []string
}

func (w *rowLogWriter) Null()             { w.row = append(w.row, "null") }
func (w *rowLogWriter) String(v string)   { w.row = append(w.row, v) }
func (w *rowLogWriter) Float64(v float64) { w.row = append(w.row, "f") }
func (w *rowLogWriter) EndRow(rowmodel.Meta) error {
	w.log.rows[w.resource] = append(w.log.rows[w.resource], strings.Join(w.row, ","))
	w.row = nil
	return nil
}

func configured(t *testing.T, fns transform.FunctionService, cfg map[string]any) *Source {
	t.Helper()
	s := New()
	s.UseFunctions(fns)
	if err := s.Configure(context.Background(), filament.NewConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	return s
}

func searchConfig(params map[string]any) map[string]any {
	return map[string]any{"function": search.ID, "primary_key": []any{"url"}, "parameters": params}
}

func TestExtractWritesTheFunctionsRows(t *testing.T) {
	fns := &fakeFunctions{contract: searchContract()}
	s := configured(t, fns, searchConfig(map[string]any{"search": "exa", "limit": float64(3)}))
	s.UseTenant("t1")
	log := &rowLog{schemas: map[string]rowmodel.Schema{}, rows: map[string][]string{}}
	if err := s.Extract(context.Background(), log, filament.ExtractOpts{Resources: []string{"web-search"}}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(log.rows["web-search"], " "), "exa/a,null exa/b,f exa/c,f"; got != want {
		t.Fatalf("rows = %q, want %q", got, want)
	}
	if schema := log.schemas["web-search"]; len(schema.PrimaryKey) != 1 || schema.PrimaryKey[0] != "url" || len(schema.Fields) != 2 {
		t.Fatalf("schema = %+v", schema)
	}
	for _, tenant := range fns.tenants {
		if tenant != "t1" {
			t.Fatalf("called alchemy as %q, want t1", tenant)
		}
	}
}

func TestExtractHonorsLimitAndNullableParameters(t *testing.T) {
	fns := &fakeFunctions{contract: searchContract()}
	s := configured(t, fns, searchConfig(map[string]any{"search": "exa"}))
	log := &rowLog{schemas: map[string]rowmodel.Schema{}, rows: map[string][]string{}}
	ctx := identity.WithTenant(context.Background(), "t2")
	if err := s.Extract(ctx, log, filament.ExtractOpts{Resources: []string{"r"}, Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if len(log.rows["r"]) != 1 || fns.tenants[0] != "t2" {
		t.Fatalf("rows = %v, tenants = %v", log.rows["r"], fns.tenants)
	}
}

func TestSelectColumnsNarrowsSchemaAndRows(t *testing.T) {
	s := configured(t, &fakeFunctions{contract: searchContract()}, searchConfig(map[string]any{"search": "exa"}))
	s.UseTenant("t1")
	if err := s.SelectColumns(map[string][]string{"r": {"url"}}); err != nil {
		t.Fatal(err)
	}
	log := &rowLog{schemas: map[string]rowmodel.Schema{}, rows: map[string][]string{}}
	if err := s.Extract(context.Background(), log, filament.ExtractOpts{Resources: []string{"r"}}); err != nil {
		t.Fatal(err)
	}
	if got := log.schemas["r"].Fields; len(got) != 1 || got[0].Name != "url" {
		t.Fatalf("fields = %+v", got)
	}
	for _, row := range log.rows["r"] {
		if strings.Contains(row, ",") {
			t.Fatalf("row %q carries an unselected column", row)
		}
	}
	if err := s.SelectColumns(map[string][]string{"r": {"missing"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Schema(context.Background(), "r"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("err = %v, want an unknown column error", err)
	}
}

func TestDiscoverNamesTheFunction(t *testing.T) {
	s := configured(t, &fakeFunctions{contract: searchContract()}, searchConfig(nil))
	s.UseTenant("t1")
	res, err := s.Discover(context.Background(), filament.DiscoverOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Resources) != 1 || res.Resources[0].Name != "web-search" || res.Resources[0].PrimaryKey[0] != "url" {
		t.Fatalf("resources = %+v", res.Resources)
	}
}

func TestRejections(t *testing.T) {
	nested := searchContract()
	nested.Input = arrow.NewSchema([]arrow.Field{{Name: "tags", Type: arrow.ListOf(arrow.BinaryTypes.String)}}, nil)
	listed := searchContract()
	listed.Output = arrow.NewSchema([]arrow.Field{{Name: "url", Type: arrow.ListOf(arrow.BinaryTypes.String)}}, nil)
	tests := []struct {
		name     string
		contract transform.Contract
		cfg      map[string]any
		want     string
	}{
		{"missing required parameter", searchContract(), searchConfig(map[string]any{"limit": float64(1)}), `parameter "search" is required`},
		{"unknown parameter", searchContract(), searchConfig(map[string]any{"search": "x", "page": float64(1)}), `parameter "page" is not an input`},
		{"wrong parameter type", searchContract(), searchConfig(map[string]any{"search": "x", "limit": "many"}), `parameter "limit" is not a int64`},
		{"nested input", nested, searchConfig(map[string]any{"tags": "x"}), "only scalar inputs"},
		{"unsupported output type", listed, searchConfig(map[string]any{"search": "x"}), "has no filament type"},
		{"key outside the output", searchContract(), map[string]any{"function": search.ID, "primary_key": []any{"id"}, "parameters": map[string]any{"search": "x"}}, `primary key column "id" is not in the function's output`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := configured(t, &fakeFunctions{contract: tt.contract}, tt.cfg)
			s.UseTenant("t1")
			log := &rowLog{schemas: map[string]rowmodel.Schema{}, rows: map[string][]string{}}
			err := s.Extract(context.Background(), log, filament.ExtractOpts{Resources: []string{"r"}})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			}
		})
	}

	for name, cfg := range map[string]map[string]any{
		"no function":            {},
		"parameters not object":  {"function": "fn", "parameters": "x"},
		"primary key not a list": {"function": "fn", "primary_key": "url"},
	} {
		if err := New().Validate(filament.NewConfig(cfg)); err == nil {
			t.Fatalf("%s: config was accepted", name)
		}
	}
	if err := configured(t, nil, searchConfig(nil)).Extract(context.Background(), nil, filament.ExtractOpts{}); err == nil {
		t.Fatal("a source without a function service ran")
	}
}

func TestConnectionChecksInputsAndOutput(t *testing.T) {
	nested := searchContract()
	nested.Input = arrow.NewSchema([]arrow.Field{{Name: "tags", Type: arrow.ListOf(arrow.BinaryTypes.String)}}, nil)
	for name, tt := range map[string]struct {
		contract transform.Contract
		want     string
	}{
		"usable":       {searchContract(), ""},
		"nested input": {nested, "only scalar inputs"},
	} {
		s := New()
		s.UseFunctions(&fakeFunctions{contract: tt.contract})
		s.UseTenant("t1")
		err := s.TestConnection(context.Background(), filament.NewConfig(searchConfig(nil)))
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Fatalf("%s: error = %v, want %q", name, err, tt.want)
		}
	}
}

func TestExtractCallsTheLatestVersion(t *testing.T) {
	fns := &fakeFunctions{contract: searchContract()}
	s := configured(t, fns, map[string]any{"function": search.ID, "parameters": map[string]any{"search": "exa"}})
	s.UseTenant("t1")
	log := &rowLog{schemas: map[string]rowmodel.Schema{}, rows: map[string][]string{}}
	if err := s.Extract(context.Background(), log, filament.ExtractOpts{Resources: []string{"r"}}); err != nil {
		t.Fatal(err)
	}
	if len(fns.resolved) != 1 || fns.resolved[0] != search {
		t.Fatalf("resolved %v, want %v", fns.resolved, search)
	}
}

func TestInputBatchFillsWhatAFormLeavesUnset(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "fresh", Type: arrow.FixedWidthTypes.Boolean},
		{Name: "min_score", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "note", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)
	rec, err := inputBatch(schema, map[string]any{"min_score": "", "note": ""})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Release()
	if fresh := rec.Column(0).(*array.Boolean); fresh.IsNull(0) || fresh.Value(0) {
		t.Fatal("an unset required boolean should be false")
	}
	if !rec.Column(1).IsNull(0) {
		t.Fatal("a cleared nullable float should be null")
	}
	if note := rec.Column(2).(*array.String); note.IsNull(0) || note.Value(0) != "" {
		t.Fatal("an empty string should stay an empty string")
	}
	required := arrow.NewSchema([]arrow.Field{{Name: "min_score", Type: arrow.PrimitiveTypes.Float64}}, nil)
	if _, err := inputBatch(required, map[string]any{"min_score": ""}); err == nil {
		t.Fatal("a cleared required float should fail")
	}
}
