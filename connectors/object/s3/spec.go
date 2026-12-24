package s3

import (
	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/internal/encoder"
	object "github.com/galaxy-io/filament/connectors/object/internal"
)

// Spec describes the sink's configuration and commit-durable write modes.
func (s *Sink) Spec() filament.SinkSpec {
	iamCredentials := &filament.FieldCondition{Field: "auth_method", Values: []string{authMethodIAMCredentials}}
	jsonFormat := &filament.FieldCondition{Field: "file_format", Values: []string{
		string(encoder.FileFormatNDJSON), string(encoder.FileFormatJSONL), string(encoder.FileFormatJSON),
	}}
	parquetFormat := &filament.FieldCondition{Field: "file_format", Values: []string{string(encoder.FileFormatParquet)}}
	return filament.SinkSpec{
		Name:         "s3",
		DisplayName:  "Amazon S3",
		Description:  "Cloud object storage for applications, backups, and data lakes, using Amazon S3 or a service compatible with the S3 API.",
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-s3-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-s3-light.svg",
		Version:      "4",
		Types:        object.TypeProfile(encoder.DefaultFileFormat),
		Config: filament.ConfigSchema{Fields: []filament.ConfigField{
			{Name: "bucket", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "Destination S3 bucket."},
			{Name: "prefix", Type: filament.FieldString, Scope: filament.ScopePipeline, Help: "Root folder for this pipeline. Each resource gets its own folder beneath it, and run manifests land in _runs. Empty defaults to the normalized source connection name."},
			{Name: "partition", Type: filament.FieldString, Default: object.DefaultPartition, Scope: filament.ScopePipeline, Help: "Folders between each resource and its files. Use {{.Date}}, {{.StartedAt}}, {{.Resource}}, and {{.Run}}, for example {{.Resource}}/dt={{.Date}}. The default writes one folder per day. Leave empty to write files directly under the resource."},
			{Name: "file_format", Type: filament.FieldEnum, Default: string(encoder.DefaultFileFormat), Scope: filament.ScopePipeline, Help: "File format used for each resource object. NDJSON and JSONL contain one object per line; JSON contains one array.", Enum: []filament.EnumOption{
				{Value: string(encoder.FileFormatNDJSON), Label: "NDJSON"},
				{Value: string(encoder.FileFormatJSONL), Label: "JSONL"},
				{Value: string(encoder.FileFormatJSON), Label: "JSON"},
				{Value: string(encoder.FileFormatParquet), Label: "Parquet"},
			}},
			{Name: "compression", Type: filament.FieldEnum, Default: string(encoder.FileFormatNDJSON.DefaultCompression()), Scope: filament.ScopePipeline, VisibleWhen: jsonFormat, Help: "Compression used for JSON files.", Enum: object.CompressionOptions(encoder.FileFormatNDJSON)},
			{Name: "compression", Type: filament.FieldEnum, Default: string(encoder.FileFormatParquet.DefaultCompression()), Scope: filament.ScopePipeline, VisibleWhen: parquetFormat, Help: "Compression used for Parquet files.", Enum: object.CompressionOptions(encoder.FileFormatParquet)},
			{Name: "region", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, Help: "AWS region; defaults to the SDK's resolved region."},
			{Name: "endpoint", Type: filament.FieldString, Scope: filament.ScopeConnection, Help: "Custom S3 endpoint, such as MinIO; defaults to AWS."},
			{Name: "path_style", Type: filament.FieldBool, Scope: filament.ScopeConnection, Help: "Use path-style bucket addressing. Defaults to true for custom endpoints."},
			{Name: "auth_method", Type: filament.FieldEnum, Default: authMethodInstanceProfile, Scope: filament.ScopeConnection, Help: "How Filament authenticates to S3.", Enum: []filament.EnumOption{
				{Value: authMethodInstanceProfile, Label: "Instance Profile"},
				{Value: authMethodIAMCredentials, Label: "IAM Credentials"},
			}},
			{Name: "access_key_id", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "AWS access key ID."},
			{Name: "secret_access_key", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "AWS secret access key."},
			{Name: "session_token", Type: filament.FieldSecret, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "Optional AWS session token for temporary credentials."},
			{Name: "part_size_mib", Type: filament.FieldInt, Default: defaultPartSizeMiB, Scope: filament.ScopePipeline, Help: "Starting multipart request size in MiB; 5 through 5120. Parts double every 1,000 parts so large objects stay within the 10,000-part limit; buffers allocate lazily."},
			{Name: "max_file_size_mib", Type: filament.FieldInt, Default: defaultFileSizeMiB, Scope: filament.ScopePipeline, Help: "Target size of each object in MiB; 5 through 1048576. A resource that grows past it continues in a new numbered object. Objects can exceed it by up to one batch."},
			{Name: "upload_concurrency", Type: filament.FieldInt, Default: defaultUploadWorkers, Scope: filament.ScopePipeline, Help: "Concurrent S3 upload operations across resources; 1 through 32. Each holds up to one part in memory."},
			{Name: "abort_stale_uploads_after", Type: filament.FieldDuration, Default: "24h", Scope: filament.ScopePipeline, Help: "Abort incomplete multipart uploads under the prefix that are older than this, such as uploads left by a crashed worker. Set it longer than your longest run. 0 disables the sweep, and a sink without a prefix never sweeps."},
		}},
		SchemaField: "prefix",
		Capabilities: filament.SinkCapabilities{
			EncodedIntegrity:    true,
			Schematized:         true,
			PreferredBatchRows:  preferredBatchRows,
			PreferredBatchBytes: defaultPartSizeMiB << 20,
			WritePolicies: object.CommitDurableCapabilities(
				filament.IngestionFullAppend,
				filament.IngestionCDCAppend,
				filament.IngestionFullReplace,
			),
		},
	}
}
