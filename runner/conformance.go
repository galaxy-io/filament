package runner

import (
	"context"
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
	"github.com/galaxy-io/filament/telemetry"
)

// conformanceFor builds a run's conformance stage from the type bounds its
// two connectors declare. Every run has one, so a value a source had to null
// is counted even when the sink declares nothing. Call it once the sink is
// open, because a sink's bounds may depend on its configuration.
func conformanceFor(spec filament.RunSpec, src filament.Source, snk filament.Sink) *pipeline.Conformance {
	c := &pipeline.Conformance{
		Reviews:     spec.SchemaReviews,
		ReviewScope: filament.SchemaReviewScope(spec.Tenant, spec.PipelineID, spec.CheckpointRoute, spec.SourceConnectionID, spec.SinkConnectionID, spec.Sink),
		From:        filament.TypeProfileOf(src, src.Spec().Types),
		To:          filament.TypeProfileOf(snk, snk.Spec().Types),
	}
	if policy, ok := snk.(filament.SchemaPolicySink); ok {
		c.SafeWiden = policy.SchemaPolicy() == schema.SafeWiden
	}
	if spec.Options.DisableConformance {
		c.Mode = conform.Enforce
	}
	return c
}

// landedSchema fits a shaped destination schema to the sink's types, so the
// DDL matches the batches the pipeline writes.
func landedSchema(c *pipeline.Conformance, resource string, shaped rowmodel.Schema) (rowmodel.Schema, error) {
	if c == nil {
		return shaped, nil
	}
	shaped.Resource = resource
	landed, err := c.Landed(shaped)
	if err != nil {
		return rowmodel.Schema{}, telemetry.WithErrorType(telemetry.ErrorTypeConformance, fmt.Errorf("conformance for %q: %w", resource, err))
	}
	return landed, nil
}

// loadDestinations snapshots live sizes once for both DDL and batch plans.
func loadDestinations(ctx context.Context, c *pipeline.Conformance, snk filament.Sink, spec filament.RunSpec, p *pipeline.Pipeline) error {
	profiler, ok := snk.(filament.DestinationProfiler)
	if !ok || c == nil {
		return nil
	}
	c.Destinations = make(map[string]conform.Destination, len(spec.Resources))
	for _, resource := range spec.Resources {
		dest, _ := destinationSchema(resource, rowmodel.Schema{}, spec.WritePolicies)
		live, err := profiler.DestinationColumns(ctx, dest)
		if err != nil {
			failure := &resourceError{resource: resource, err: fmt.Errorf("inspect destination %q: %w", dest, err)}
			if p == nil || ctx.Err() != nil {
				return failure
			}
			if err := p.FailPreparation(resource, failure); err != nil {
				return err
			}
			continue
		}
		c.Destinations[resource] = live
	}
	return nil
}
