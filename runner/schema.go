package runner

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	schemadrift "github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/transform"
)

// resourceError names the resource whose preparation failed a run.
type resourceError struct {
	resource string
	err      error
}

func (e *resourceError) Error() string { return e.err.Error() }
func (e *resourceError) Unwrap() error { return e.err }

// ensureSchemas drives a Schematized sink's DDL from the discovered source
// schemas for each named resource. It is a no-op when the sink isn't
// schema-aware. A transform is applied to the source schema before the CDC and
// audit shaping, so the DDL matches what the pipeline writes.
func ensureSchemas(ctx context.Context, em *emitter, snk filament.Sink, spec *filament.RunSpec, schemas map[string]rowmodel.Schema, def *transform.Definition, contracts transform.Contracts, conformance *pipeline.Conformance, p *pipeline.Pipeline) error {
	sch, ok := snk.(filament.Schematized)
	if !ok {
		return nil
	}
	if err := loadDestinations(ctx, conformance, snk, *spec, p); err != nil {
		return err
	}
	if err := filterPreparation(spec, p); err != nil {
		return err
	}
	var replacements []func() error
	ctx = schemadrift.WithDeferredReplacements(ctx, func(reset func() error) { replacements = append(replacements, reset) })
	for _, res := range spec.Resources {
		if err := ensureSchema(ctx, em, sch, *spec, schemas[res], def, contracts, conformance, res); err != nil {
			failure := &resourceError{resource: res, err: err}
			var block *schemadrift.BlockError
			if ctx.Err() != nil || !errors.As(err, &block) || block.Resource != destinationOf(*spec, res) {
				return failure
			}
			if err := p.FailPreparation(res, failure); err != nil {
				return err
			}
		}
	}
	if err := filterPreparation(spec, p); err != nil {
		return err
	}
	for _, reset := range replacements {
		if err := reset(); err != nil {
			return err
		}
	}
	return nil
}

// Never pass an empty selection to a source that might interpret it as all.
func filterPreparation(spec *filament.RunSpec, p *pipeline.Pipeline) error {
	if q := p.Quarantined(); len(q) > 0 {
		if allQuarantined(spec.Resources, q) {
			return errEveryResourceFailed(q)
		}
		spec.Resources = healthyResources(spec.Resources, q)
		spec.Resync = healthyResources(spec.Resync, q)
	}
	return nil
}

func ensureSchema(ctx context.Context, em *emitter, sch filament.Schematized, spec filament.RunSpec, schema rowmodel.Schema, def *transform.Definition, contracts transform.Contracts, conformance *pipeline.Conformance, res string) error {
	sourceModel := schema
	ingestionType := filament.TypeFor(spec.IngestionTypes, res)
	if def != nil {
		if schema.Resource == "" {
			schema.Resource = res
		}
		// The source has already narrowed schema to the selection.
		plan, err := transform.Compile(def, rowmodel.InputFor(schema, nil, filament.IsCDCIngestion(ingestionType)), transform.WithContracts(contracts))
		if err != nil {
			return fmt.Errorf("transform for %q: %w", res, err)
		}
		schema = plan.Schema()
	}
	schema, err := auditSchema(schema, filament.IsCDCIngestion(ingestionType), ingestionType == filament.IngestionCDCAppend)
	if err != nil {
		return fmt.Errorf("schema for %q: %w", res, err)
	}
	if schema, err = landedSchema(conformance, res, schema); err != nil {
		return err
	}
	destination, schema := destinationSchema(res, schema, spec.WritePolicies)
	if err := prepareDestination(ctx, em, sch, conformance, res, destination, sourceModel, schema); err != nil {
		return fmt.Errorf("ensure schema for %q: %w", res, err)
	}
	return nil
}

// auditSchema shapes a source schema into the destination layout. CDC append
// keeps every change as history, and every run materializes its lineage, so
// the sink table and the batches the pipeline builds always agree.
func auditSchema(schema rowmodel.Schema, cdc, cdcAppend bool) (rowmodel.Schema, error) {
	if cdcAppend {
		schema = rowmodel.AsCDCAppendHistory(schema)
	}
	return rowmodel.WithAuditFields(schema, cdc)
}

// loadSinkSchemas fetches metadata only for sinks that require typed DDL.
// Reuse supplied schemas, and keep naming independent of metadata discovery.
func loadSinkSchemas(ctx context.Context, src filament.Source, snk filament.Sink, resources []string, schemas map[string]rowmodel.Schema) (map[string]rowmodel.Schema, error) {
	if _, required := snk.(filament.Schematized); !required {
		return schemas, nil
	}
	out := maps.Clone(schemas)
	if out == nil {
		out = make(map[string]rowmodel.Schema, len(resources))
	}
	provider, available := src.(filament.SchemaProvider)
	for _, resource := range resources {
		if _, loaded := out[resource]; loaded {
			continue
		}
		if !available {
			return nil, fmt.Errorf("source %q must provide resource schemas", src.Spec().Name)
		}
		schema, err := provider.Schema(ctx, resource)
		if err != nil {
			return nil, fmt.Errorf("schema for %q: %w", resource, err)
		}
		out[resource] = schema
	}
	return out, nil
}

// resolveContracts fetches, once per run, the contracts the run's resources reference, failing on the first that cannot run.
func resolveContracts(ctx context.Context, tenant filament.TenantID, fns transform.FunctionService, def *transform.Definition, resources []string) (transform.Contracts, error) {
	refs := def.Functions(resources...)
	if len(refs) == 0 {
		return nil, nil
	}
	if fns == nil {
		return nil, errors.New("the transform calls alchemy functions, but alchemy is not configured on this worker")
	}
	contracts := fns.Resolve(ctx, tenant, refs)
	for _, ref := range refs {
		if _, err := contracts.Contract(ref); err != nil {
			return nil, err
		}
	}
	return contracts, nil
}
