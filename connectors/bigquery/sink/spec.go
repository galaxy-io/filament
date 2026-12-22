package bigquery

import (
	"time"

	"github.com/galaxy-io/filament"
	bigqueryconnection "github.com/galaxy-io/filament/connectors/bigquery/internal/connection"
)

// Spec describes the sink's connection configuration and write capabilities.
func (*Sink) Spec() filament.SinkSpec {
	return filament.SinkSpec{
		Name:         sinkName,
		DisplayName:  "Google BigQuery",
		Description:  "Serverless data platform from Google Cloud for analyzing large datasets with SQL and Python, without managing the underlying infrastructure.",
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-bigquery-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-bigquery-light.svg",
		Version:      "1",
		Types:        typeProfile,
		Config: filament.ConfigSchema{Fields: append(bigqueryconnection.Fields(), filament.ConfigField{
			Name: "dataset", Type: filament.FieldString, Scope: filament.ScopePipeline,
			Help: "Destination dataset. Empty defaults to the normalized source connection name.",
		})},
		SchemaField: "dataset",
		Capabilities: filament.SinkCapabilities{
			PartialUpdateModes:     []filament.WriteMode{filament.WriteMerge},
			Schematized:            true,
			EncodedIntegrity:       true,
			PreferredBatchRows:     20_000,
			PreferredBatchBytes:    8 << 20,
			PreferredFlushInterval: 10 * time.Second,
			WritePolicies: bigQueryWriteCapabilities(
				filament.IngestionFullReplace,
				filament.IngestionFullAppend,
				filament.IngestionFullUpsert,
				filament.IngestionIncrementalAppend,
				filament.IngestionIncrementalUpsert,
				filament.IngestionIncrementalDelete,
				filament.IngestionCDCMerge,
				filament.IngestionCDCAppend,
			),
		},
	}
}

func bigQueryWriteCapabilities(types ...filament.IngestionType) []filament.WritePolicyCapability {
	capabilities := filament.WriteCapabilities(types...)
	for i := range capabilities {
		capabilities[i].Durability = filament.DurabilityAfterCommit
		capabilities[i].Atomicity = filament.AtomicityResource
	}
	return capabilities
}
