// Package connection resolves and validates the Databricks connection
// configuration shared by every Databricks sink mechanism (Zerobus today).
package connection

import "github.com/galaxy-io/filament"

// Compression codecs accepted by the ipc_compression field.
const (
	CompressionNone = "none"
	CompressionLZ4  = "lz4"
	CompressionZstd = "zstd"
)

// Delivery guarantees accepted by the delivery field.
const (
	DeliveryAtLeastOnce = "at_least_once"
	DeliveryExactlyOnce = "exactly_once"
)

// DefaultSchema leaves the destination schema empty so the server can default
// it from the normalized source connection name.
const DefaultSchema = ""

// Fields returns the configuration schema for the Databricks connection plus
// the pipeline-scoped destination fields.
func Fields() []filament.ConfigField {
	return []filament.ConfigField{
		{Name: "workspace_url", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "Databricks workspace URL, e.g. https://dbc-xxxxxxxx.cloud.databricks.com"},
		{Name: "zerobus_endpoint", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "Zerobus ingest gRPC endpoint, e.g. <workspace-id>.zerobus.<region>.cloud.databricks.com"},
		{Name: "client_id", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "OAuth service-principal application ID"},
		{Name: "client_secret", PreservesContinuity: true, Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, Help: "OAuth service-principal secret"},
		{Name: "warehouse_id", PreservesContinuity: true, Type: filament.FieldString, Scope: filament.ScopeConnection, Help: "SQL warehouse ID that runs the DDL and grants when create_table is enabled"},
		{Name: "catalog", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "Unity Catalog catalog holding the destination schemas and tables. The service principal is granted on it."},
		{Name: "schema", Type: filament.FieldString, Default: DefaultSchema, Scope: filament.ScopePipeline, Help: "Destination schema. Empty defaults to the normalized source connection name."},
		{Name: "create_table", PreservesContinuity: true, Type: filament.FieldBool, Default: false, Scope: filament.ScopePipeline, Help: "Create the destination schema and Delta tables if they do not exist and grant the service principal on them (requires warehouse_id)."},
		{Name: "delivery", Type: filament.FieldEnum, Default: DeliveryAtLeastOnce, Enum: []filament.EnumOption{{Value: DeliveryAtLeastOnce, Label: "At least once"}, {Value: DeliveryExactlyOnce, Label: "Exactly once"}}, Scope: filament.ScopePipeline, Help: "Exactly once writes continuous runs through Zerobus persistent streams and skips rows a replay already landed. It needs a source whose replay repeats the same rows, such as PostgreSQL or SQL Server, and a run from any other source fails before it starts. A new stream takes protobuf records, or JSON records when a column name is not a protobuf field name. A stream keeps its record type, so one an earlier release created with JSON records goes on taking JSON records. Bounded runs always deliver at least once."},
		{Name: "ipc_compression", PreservesContinuity: true, Type: filament.FieldEnum, Default: CompressionNone, Enum: []filament.EnumOption{{Value: CompressionNone, Label: "None"}, {Value: CompressionLZ4, Label: "LZ4"}, {Value: CompressionZstd, Label: "Zstd"}}, Scope: filament.ScopePipeline, Help: "Arrow IPC compression codec used on the Zerobus ingest stream."},
	}
}
