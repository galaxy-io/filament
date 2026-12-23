package sqlserver

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/sqlserver/internal/connection"
)

// Spec describes the sink's config fields and write capabilities.
func (t *Sink) Spec() filament.SinkSpec {
	display, description, logo := "Microsoft SQL Server", "Microsoft's relational database, self-managed on premises or on a VM, loaded through bulk copy.", "mssql"
	if t.profile == connection.AzureSQL {
		display, description, logo = "Azure SQL", "Azure SQL Database and Azure SQL Managed Instance, loaded through bulk copy.", "azure"
	}
	return filament.SinkSpec{
		Name:         t.Name(),
		DisplayName:  display,
		Description:  description,
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-" + logo + "-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-" + logo + "-light.svg",
		Version:      "1",
		Types:        typeProfile,
		IsPreview:    true,
		Config: filament.ConfigSchema{Fields: append(t.profile.Fields(), []filament.ConfigField{
			{Name: "schema", Type: filament.FieldString, Default: defaultSchema, Scope: filament.ScopePipeline, Help: "Destination schema, created when missing. Empty takes the normalized name of the pipeline's source connection, or dbo when the pipeline has none or several."},
			{Name: "table_lock", Type: filament.FieldBool, Scope: filament.ScopePipeline, Help: "Bulk load append and replace batches with a table lock. Upsert and merge do not use it. Faster, and can make the load minimally logged on an eligible table under the simple or bulk-logged recovery model, but blocks readers and other writers of the table during each load."},
		}...)},
		SchemaField: "schema",
		Capabilities: filament.SinkCapabilities{
			PartialUpdateModes:  []filament.WriteMode{filament.WriteMerge},
			Schematized:         true,
			EncodedIntegrity:    true,
			PreferredBatchRows:  16384,
			PreferredBatchBytes: 32 << 20,
			WritePolicies: filament.WriteCapabilities(
				filament.IngestionFullReplace,
				filament.IngestionFullAppend,
				filament.IngestionFullUpsert,
				filament.IngestionIncrementalUpsert,
				filament.IngestionCDCMerge,
				filament.IngestionCDCAppend,
			),
		},
	}
}
