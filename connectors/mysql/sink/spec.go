package mysql

import (
	"github.com/galaxy-io/filament"
	mysqlconnection "github.com/galaxy-io/filament/connectors/mysql/internal/connection"
	"github.com/galaxy-io/filament/connectors/mysql/internal/mariadb"
)

// Spec describes the sink's config fields and write capabilities.
func (t *Sink) Spec() filament.SinkSpec {
	spec := t.mysqlSpec()
	if t.flavor == flavorMariaDB {
		spec.Name, spec.DisplayName, spec.Version = mariadb.Name, "MariaDB", "1"
		spec.Description = "Open source relational database, a fork of MySQL, that uses SQL to store, organize, and query application data in related tables."
		spec.DarkLogoURL, spec.LightLogoURL = "", ""
	}
	return spec
}

func (t *Sink) mysqlSpec() filament.SinkSpec {
	product := "MySQL"
	if t.flavor == flavorMariaDB {
		product = "MariaDB"
	}
	return filament.SinkSpec{
		Name:         "mysql",
		DisplayName:  "MySQL",
		Description:  "Open source relational database management system that uses SQL to store, organize, and query application data in related tables.",
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-mysql-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-mysql-light.svg",
		Version:      "2",
		Types:        t.flavor.typeProfile(),
		Config: filament.ConfigSchema{Fields: append(mysqlconnection.Fields(product, t.reverseTunnelHost), []filament.ConfigField{
			{Name: "database", Type: filament.FieldString, Scope: filament.ScopePipeline, Help: "Destination database. Empty defaults to the normalized source connection name."},
			{Name: "mode", Type: filament.FieldEnum, Default: "typed", Enum: []filament.EnumOption{{Value: "typed", Label: "Typed"}}, Scope: filament.ScopePipeline, Help: "Destination table mode"},
			{Name: "schema_evolution", PreservesContinuity: true, Type: filament.FieldEnum, Default: "disabled", Scope: filament.ScopePipeline, Enum: []filament.EnumOption{{Value: "disabled", Label: "Disabled"}, {Value: "strict", Label: "Block schema changes"}, {Value: "nullable_add", Label: "Allow backward compatible additions"}, {Value: "safe_widen", Label: "Allow nullable additions and safe widening"}}, Help: "Compare complete source schemas with destination tables before writing. Other changes block the run."},
		}...)},
		SchemaField: "database",
		Capabilities: filament.SinkCapabilities{
			PartialUpdateModes:  []filament.WriteMode{filament.WriteMerge},
			Schematized:         true,
			EncodedIntegrity:    true,
			PreferredBatchRows:  4096,
			PreferredBatchBytes: 16 << 20,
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
