package motherduck

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/motherduck/internal/connection"
)

// Spec describes the sink's configuration and supported write policies.
func (s *Sink) Spec() filament.SinkSpec {
	return filament.SinkSpec{
		Name:         sinkName,
		DisplayName:  "MotherDuck",
		Description:  "Serverless DuckDB with typed Arrow batch loading.",
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-motherduck-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-motherduck-light.svg",
		Version:      "1",
		Types:        typeProfile,
		IsPreview:    true,
		Config: filament.ConfigSchema{Fields: append(connection.Fields(), filament.ConfigField{
			Name: "schema", Type: filament.FieldString, Default: defaultSchema, Scope: filament.ScopePipeline,
			Help: "Destination schema.",
		})},
		SchemaField: "schema",
		Capabilities: filament.SinkCapabilities{
			Schematized:         true,
			PreferredBatchRows:  100_000,
			PreferredBatchBytes: 64 << 20,
			WritePolicies: writeCapabilities(
				filament.IngestionFullReplace,
				filament.IngestionFullAppend,
				filament.IngestionFullUpsert,
				filament.IngestionIncrementalUpsert,
				filament.IngestionCDCAppend,
			),
		},
	}
}

// writeCapabilities marks the staged modes durable only after Commit. Replace
// and upsert batches sit in a run-scoped stage table until then, and reopening
// the resource drops that stage, so a checkpoint saved at Apply would skip rows
// that never reached the destination. Commit promotes each resource's stage in
// one transaction. Append writes the destination directly.
func writeCapabilities(types ...filament.IngestionType) []filament.WritePolicyCapability {
	capabilities := filament.WriteCapabilities(types...)
	for i := range capabilities {
		if capabilities[i].Mode != filament.WriteAppend {
			capabilities[i].Durability = filament.DurabilityAfterCommit
			capabilities[i].Atomicity = filament.AtomicityResource
		}
	}
	return capabilities
}
