package runner

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

// prepareSinkResources resolves output names once, before opening the sink. The
// source-facing spec keeps its identities and gains write-boundary mappings;
// the sink-facing copy uses output identities throughout. No connector needs
// to interpret destination labels.
func prepareSinkResources(ctx context.Context, src filament.Source, snk filament.Sink, spec *filament.RunSpec, schemas map[string]rowmodel.Schema) (filament.RunSpec, map[string]rowmodel.Schema, error) {
	var err error
	schemas, err = loadSinkSchemas(ctx, src, snk, spec.Resources, schemas)
	if err != nil {
		return filament.RunSpec{}, nil, err
	}
	policies := maps.Clone(spec.WritePolicies)
	if policies == nil {
		policies = make(map[string]filament.WritePolicy)
	}
	out := *spec
	out.Resources = make([]string, 0, len(spec.Resources))
	out.WritePolicies = make(map[string]filament.WritePolicy)
	out.IngestionTypes = make(map[string]filament.IngestionType)
	out.CursorConfigs = make(map[string]filament.ResourceCursorConfig)
	out.SinkConfigs = make(map[string]map[string]any)
	if policy, ok := policies[""]; ok {
		policy.DestinationResource = ""
		out.WritePolicies[""] = policy
	}
	if ingestion, ok := spec.IngestionTypes[""]; ok {
		out.IngestionTypes[""] = ingestion
	}
	seen := make(map[string]string)
	for _, resource := range spec.Resources {
		policy, ok := policies[resource]
		if !ok {
			policy = policies[""]
		}
		destination := policy.DestinationResource
		if destination == "" {
			if namer, ok := src.(filament.DestinationResourceNamer); ok {
				destination = namer.DestinationResource(resource)
			}
		}
		if destination == "" {
			destination = schemas[resource].DestinationResource
		}
		if destination == "" {
			destination = resource
		}
		if _, supportsQuarantine := snk.(filament.RowQuarantineSink); supportsQuarantine && strings.EqualFold(destination, filament.QuarantineTable) {
			return filament.RunSpec{}, nil, fmt.Errorf("destination %q is reserved for row quarantine", destination)
		}
		if previous, exists := seen[destination]; exists && previous != resource {
			return filament.RunSpec{}, nil, fmt.Errorf("resources %q and %q share destination %q; provide distinct labels", previous, resource, destination)
		}
		seen[destination] = resource
		policy.DestinationResource = destination
		policies[resource] = policy
		policy.Resource = destination
		policy.DestinationResource = ""
		out.WritePolicies[destination] = policy
		out.Resources = append(out.Resources, destination)
		if ingestion, ok := spec.IngestionTypes[resource]; ok {
			out.IngestionTypes[destination] = ingestion
		}
		if cursor, ok := spec.CursorConfigs[resource]; ok {
			out.CursorConfigs[destination] = cursor
		}
		if config, ok := spec.SinkConfigs[resource]; ok {
			out.SinkConfigs[destination] = config
		}
	}
	spec.WritePolicies = policies
	return out, schemas, nil
}

func destinationSchema(resource string, schema rowmodel.Schema, policies map[string]filament.WritePolicy) (string, rowmodel.Schema) {
	destination := policies[resource].DestinationResource
	if destination == "" {
		destination = resource
	}
	schema = schema.Clone()
	schema.Resource = destination
	schema.DestinationResource = ""
	return destination, schema
}

func rowQuarantineLimit(spec filament.RunSpec, sink filament.Sink, cdc bool) (int, error) {
	limit, err := filament.QuarantineLimit(filament.NewConfig(spec.Sink.Config))
	if err != nil || limit == 0 {
		return 0, err
	}
	if cdc || spec.Options.Execution.Normalize() == filament.ExecutionContinuous {
		return 0, fmt.Errorf("row quarantine requires bounded execution without CDC")
	}
	if _, ok := sink.(filament.RowQuarantineSink); !ok {
		return 0, fmt.Errorf("sink %q does not support row quarantine", sink.Name())
	}
	return limit, nil
}
