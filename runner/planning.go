package runner

import (
	"context"
	"errors"
	"maps"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
)

// Before the pipeline starts there is no inlet to report failures to. Hold
// them until they can go through the same quarantine limits as read failures.
type planningFailures map[string]pipeline.Quarantine

func planningSource(src filament.Source, spec filament.RunSpec) filament.ResourcePlanningSource {
	s, ok := src.(filament.ResourcePlanningSource)
	if !ok || !s.IsolatesResourceFailures() || !spec.Options.IsolateResourceFailures {
		return nil
	}
	if filament.IsCDC(spec.IngestionTypes) || spec.Options.Execution.Normalize() == filament.ExecutionContinuous {
		return nil
	}
	return s
}

// A missing plan normally means a full read. Explicitly remove failed
// resources so that extraction cannot read them from the beginning.
func (f planningFailures) wrap(extract extractorFunc) extractorFunc {
	if len(f) == 0 {
		return extract
	}
	return func(ctx context.Context, sink filament.RecordSink, opts filament.ExtractOpts) error {
		reporter, ok := sink.(filament.ResourceFailureReporter)
		for _, name := range pipeline.QuarantinedResources(f) {
			if !ok {
				return f[name].Err
			}
			reporter.FailResource(name, f[name].Err)
		}
		opts.Resources = healthyResources(opts.Resources, f)
		if len(opts.Resources) == 0 {
			return nil
		}
		return extract(ctx, sink, opts)
	}
}

func (f planningFailures) contain(ctx context.Context, src filament.ResourcePlanningSource, name string, err error) bool {
	// Shared cursor validation runs before the connector's checkpoint planner.
	var scoped *filament.ResourceError
	named := errors.As(err, &scoped) && scoped.Resource == name
	if ctx.Err() != nil || (!named && !src.IsResourcePlanningError(err)) {
		return false
	}
	f[name] = pipeline.Quarantine{Err: err}
	return true
}

// Plan only named, independent resources separately. Keep the original
// batched call for sources with cross-resource planning constraints.
func (f planningFailures) checkpoints(ctx context.Context, src filament.ResourcePlanningSource, names []string, plan func([]string) (map[string]filament.Checkpoint, error)) (map[string]filament.Checkpoint, error) {
	if src == nil {
		return plan(names)
	}
	out := make(map[string]filament.Checkpoint, len(names))
	for _, name := range names {
		cps, err := plan([]string{name})
		if err != nil {
			if f.contain(ctx, src, name, err) {
				continue
			}
			return nil, err
		}
		maps.Copy(out, cps)
	}
	return out, nil
}

// A failed schema or primary key lookup must keep the table out of Open,
// especially for sinks that publish empty replacements at commit.
func (f planningFailures) ingestion(ctx context.Context, src filament.Source, snk filament.Sink, spec filament.RunSpec) (filament.IngestionPlan, map[string]rowmodel.Schema, error) {
	planner := planningSource(src, spec)
	if planner == nil || len(spec.Resources) == 0 {
		plan, err := filament.ResolveIngestionPlan(ctx, src, snk, spec)
		return plan, nil, err
	}
	out := filament.IngestionPlan{IngestionTypes: map[string]filament.IngestionType{}, WritePolicies: map[string]filament.WritePolicy{}}
	maps.Copy(out.IngestionTypes, spec.IngestionTypes)
	schemas := map[string]rowmodel.Schema{}
	for _, name := range spec.Resources {
		one := spec
		one.Resources = []string{name}
		one.IngestionTypes = map[string]filament.IngestionType{name: filament.TypeFor(spec.IngestionTypes, name)}
		plan, err := filament.ResolveIngestionPlan(ctx, src, snk, one)
		if err == nil {
			var loaded map[string]rowmodel.Schema
			loaded, err = loadSinkSchemas(ctx, src, snk, one.Resources, nil)
			maps.Copy(schemas, loaded)
		}
		if err != nil {
			if f.contain(ctx, planner, name, err) {
				continue
			}
			return filament.IngestionPlan{}, nil, err
		}
		maps.Copy(out.IngestionTypes, plan.IngestionTypes)
		maps.Copy(out.WritePolicies, plan.WritePolicies)
	}
	return out, schemas, nil
}
