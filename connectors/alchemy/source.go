// Package alchemy reads the rows an alchemy function returns. A connection is one function, and a run calls its
// latest ready version once with the parameters the pipeline sets.
package alchemy

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/galaxy-io/modules/identity"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/transform"
)

// Source calls one function and emits its output as a single resource.
type Source struct {
	fns      transform.FunctionService
	tenant   filament.TenantID
	function string
	keys     []string
	params   map[string]any
	columns  map[string][]string
}

// New returns a source with no function service; UseFunctions supplies one.
func New() *Source { return &Source{} }

var (
	_ filament.Source          = (*Source)(nil)
	_ filament.Discoverable    = (*Source)(nil)
	_ filament.SchemaProvider  = (*Source)(nil)
	_ filament.LiveValidatable = (*Source)(nil)
	_ filament.TenantScoped    = (*Source)(nil)
	_ transform.FunctionUser   = (*Source)(nil)
	_ filament.ColumnSelector  = (*Source)(nil)
)

// UseFunctions sets the service the source calls.
func (s *Source) UseFunctions(fns transform.FunctionService) { s.fns = fns }

// SelectColumns narrows each resource to the listed output columns. The function still returns every column.
func (s *Source) SelectColumns(columns map[string][]string) error {
	s.columns = columns
	return nil
}

// UseTenant sets the tenant the source calls alchemy as. Without it the tenant comes from the request context.
func (s *Source) UseTenant(tenant filament.TenantID) { s.tenant = tenant }

// Spec describes the connection as one function and the pipeline as its parameters and key.
func (s *Source) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{
		Name:           Name,
		DisplayName:    "Alchemy",
		Description:    "Runtime for fast, isolated, strongly typed compute functions that acquire data with code, such as an API call, a search, or a scraped page.",
		DarkLogoURL:    "https://cdn.getgalaxy.io/sources/source-icon-alchemy-dark.svg",
		LightLogoURL:   "https://cdn.getgalaxy.io/sources/source-icon-alchemy-light.svg",
		Version:        "1",
		Modes:          []filament.ReadMode{filament.ModeFull},
		SourcePolicies: filament.SourcePolicies(filament.IngestionFullReplace, filament.IngestionFullUpsert, filament.IngestionFullAppend),
		Config: filament.ConfigSchema{Fields: []filament.ConfigField{
			{Name: "function", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "Alchemy function to call. It needs an Arrow contract whose input fields are all scalars."},
			{Name: "parameters", Type: filament.FieldObject, Scope: filament.ScopePipeline, Help: "The function's input, one value per input field."},
			{Name: "primary_key", Type: filament.FieldList, Scope: filament.ScopePipeline, Help: "Non-nullable output columns that identify a row, which upsert needs."},
		}},
		Resources: filament.ResourceCapabilities{Discoverable: true, SelectableColumns: true},
	}
}

// Validate checks the config's shape without reaching alchemy.
func (s *Source) Validate(cfg filament.Config) error {
	_, err := parse(cfg)
	return err
}

// Configure takes the function, key and parameters from cfg.
func (s *Source) Configure(_ context.Context, cfg filament.Config) error {
	parsed, err := parse(cfg)
	if err != nil {
		return err
	}
	s.function, s.keys, s.params = parsed.function, parsed.keys, parsed.params
	return nil
}

// TestConnection confirms the function version is ready and usable as a source, its inputs as well as its output.
func (s *Source) TestConnection(ctx context.Context, cfg filament.Config) error {
	if err := s.Configure(ctx, cfg); err != nil {
		return err
	}
	_, contract, err := s.contract(ctx)
	if err != nil {
		return err
	}
	if err := scalarInputs(contract.Input); err != nil {
		return err
	}
	_, err = s.selected("", contract.Output)
	return err
}

// Discover lists the function as the one resource, named after it.
func (s *Source) Discover(ctx context.Context, _ filament.DiscoverOpts) (filament.DiscoverResult, error) {
	tenant, err := s.acting(ctx)
	if err != nil {
		return filament.DiscoverResult{}, err
	}
	fn, err := s.fns.Describe(ctx, tenant, s.function)
	if err != nil {
		return filament.DiscoverResult{}, fmt.Errorf("alchemy: function %s: %w", s.function, err)
	}
	return filament.DiscoverResult{Resources: []filament.Resource{{Name: fn.Name, Selectable: true, PrimaryKey: slices.Clone(s.keys)}}}, nil
}

// Schema is the function's output schema under the configured key, whatever the resource is called.
func (s *Source) Schema(ctx context.Context, resource string) (rowmodel.Schema, error) {
	_, contract, err := s.contract(ctx)
	if err != nil {
		return rowmodel.Schema{}, err
	}
	return s.selected(resource, contract.Output)
}

// selected is resource's schema narrowed to its selected columns.
func (s *Source) selected(resource string, out *arrow.Schema) (rowmodel.Schema, error) {
	schema, err := outputSchema(resource, out, s.keys)
	if err != nil {
		return rowmodel.Schema{}, err
	}
	keep, ok := s.columns[resource]
	if !ok {
		return schema, nil
	}
	for _, name := range keep {
		if !slices.ContainsFunc(schema.Fields, func(f rowmodel.Field) bool { return f.Name == name }) {
			return rowmodel.Schema{}, fmt.Errorf("alchemy: selected column %q is not in the function's output", name)
		}
	}
	schema.Fields = slices.DeleteFunc(schema.Fields, func(f rowmodel.Field) bool { return !slices.Contains(keep, f.Name) })
	return schema, nil
}

// Extract calls the function once and writes its rows to each requested resource.
func (s *Source) Extract(ctx context.Context, sink filament.RecordSink, opts filament.ExtractOpts) error {
	tenant, err := s.acting(ctx)
	if err != nil {
		return err
	}
	ref, contract, err := s.contract(ctx)
	if err != nil {
		return err
	}
	// The output is checked before the call, so a function that cannot be a source is never run.
	if _, err := outputSchema("", contract.Output, s.keys); err != nil {
		return err
	}
	input, err := inputBatch(contract.Input, s.params)
	if err != nil {
		return err
	}
	defer input.Release()
	res, err := s.fns.Invoke(ctx, tenant, transform.Call{Function: ref}, input)
	if err != nil {
		return fmt.Errorf("alchemy: function %s: %w", ref, err)
	}
	defer res.Record.Release()
	for _, resource := range opts.Resources {
		schema, err := s.selected(resource, contract.Output)
		if err != nil {
			return err
		}
		w, err := sink.Builder(resource, 0, schema)
		if err != nil {
			return err
		}
		if err := writeRows(ctx, w, res.Record, schema, opts.Limit); err != nil {
			return fmt.Errorf("alchemy: function %s: %w", ref, err)
		}
	}
	return nil
}

// Teardown is a no-op; the source holds nothing open.
func (s *Source) Teardown(context.Context) error { return nil }

// acting is the tenant to call alchemy as, once a function service is set.
func (s *Source) acting(ctx context.Context) (filament.TenantID, error) {
	if s.fns == nil {
		return "", errors.New("alchemy is not configured")
	}
	if s.tenant != "" {
		return s.tenant, nil
	}
	tenant, ok := identity.TenantFrom(ctx)
	if !ok {
		return "", errors.New("alchemy: no tenant to call the function as")
	}
	return filament.TenantID(tenant), nil
}

// contract resolves the function's latest ready version and its contract.
func (s *Source) contract(ctx context.Context) (transform.FunctionRef, transform.Contract, error) {
	tenant, err := s.acting(ctx)
	if err != nil {
		return transform.FunctionRef{}, transform.Contract{}, err
	}
	fn, err := s.fns.Describe(ctx, tenant, s.function)
	if err != nil {
		return transform.FunctionRef{}, transform.Contract{}, fmt.Errorf("alchemy: function %s: %w", s.function, err)
	}
	if fn.Version == 0 {
		return transform.FunctionRef{}, transform.Contract{}, fmt.Errorf("alchemy: function %s has no ready version", s.function)
	}
	ref := transform.FunctionRef{ID: s.function, Version: fn.Version}
	contract, err := s.fns.Resolve(ctx, tenant, []transform.FunctionRef{ref}).Contract(ref)
	if err != nil {
		return transform.FunctionRef{}, transform.Contract{}, fmt.Errorf("alchemy: %w", err)
	}
	return ref, contract, nil
}

// outputSchema maps the function's output to a resource schema keyed by keys.
func outputSchema(resource string, out *arrow.Schema, keys []string) (rowmodel.Schema, error) {
	schema := rowmodel.Schema{Resource: resource, PrimaryKey: slices.Clone(keys), Fields: make([]rowmodel.Field, 0, out.NumFields())}
	for _, af := range out.Fields() {
		if rowmodel.IsReservedColumn(af.Name) {
			return rowmodel.Schema{}, fmt.Errorf("alchemy: function output %q is a reserved column", af.Name)
		}
		f, err := arrowbatch.FieldOf(arrow.Field{Name: af.Name, Type: af.Type, Nullable: af.Nullable})
		if err != nil {
			return rowmodel.Schema{}, fmt.Errorf("alchemy: function output: %w", err)
		}
		schema.Fields = append(schema.Fields, f)
	}
	for _, key := range keys {
		i := slices.IndexFunc(schema.Fields, func(f rowmodel.Field) bool { return f.Name == key })
		if i < 0 {
			return rowmodel.Schema{}, fmt.Errorf("alchemy: primary key column %q is not in the function's output", key)
		}
		if schema.Fields[i].Nullable {
			return rowmodel.Schema{}, fmt.Errorf("alchemy: primary key column %q is nullable in the function's output", key)
		}
	}
	return schema, nil
}
