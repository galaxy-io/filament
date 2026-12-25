package delta

import (
	"time"

	"github.com/galaxy-io/filament"
)

// Spec reports the sink's capabilities and configuration surface.
func (s *Sink) Spec() filament.SinkSpec {
	objectStorage := &filament.FieldCondition{Field: "storage", Values: []string{storageS3, storageGCS}}
	s3Storage := &filament.FieldCondition{Field: "storage", Values: []string{storageS3}}
	localStorage := &filament.FieldCondition{Field: "storage", Values: []string{storageLocal}}
	iamCredentials := &filament.FieldCondition{Field: "auth_method", Values: []string{authIAMCredentials}}
	return filament.SinkSpec{
		Name:        "delta",
		DisplayName: "Delta Lake",
		Description: "Open table format that stores Parquet data files with a transaction log, so Spark, Databricks, DuckDB, Trino, and other engines can read the same tables.",
		Version:     "1",
		IsPreview:   true,
		Config: filament.ConfigSchema{Fields: []filament.ConfigField{
			{Name: "storage", Type: filament.FieldEnum, Required: true, Default: storageS3, Scope: filament.ScopeConnection, Help: "Where the tables live.", Enum: []filament.EnumOption{
				{Value: storageS3, Label: "Amazon S3"},
				{Value: storageGCS, Label: "Google Cloud Storage"},
				{Value: storageLocal, Label: "Local directory"},
			}},
			{Name: "bucket", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, VisibleWhen: objectStorage, Help: "Bucket that holds the tables."},
			{Name: "directory", Type: filament.FieldString, Required: true, Scope: filament.ScopeConnection, VisibleWhen: localStorage, Help: "Absolute path of an existing directory on the worker that holds the tables."},
			{Name: "region", Type: filament.FieldString, Scope: filament.ScopeConnection, VisibleWhen: s3Storage, Help: "AWS region. Empty uses the SDK's resolved region."},
			{Name: "endpoint", Type: filament.FieldString, Scope: filament.ScopeConnection, VisibleWhen: s3Storage, Help: "Custom S3 endpoint, such as MinIO. Empty uses AWS. The service must support conditional writes."},
			{Name: "path_style", Type: filament.FieldBool, Scope: filament.ScopeConnection, VisibleWhen: s3Storage, Help: "Use path-style bucket addressing. Defaults to true for custom endpoints."},
			{Name: "auth_method", Type: filament.FieldEnum, Default: authInstanceProfile, Scope: filament.ScopeConnection, VisibleWhen: s3Storage, Help: "How Filament authenticates to S3. Google Cloud Storage uses Application Default Credentials.", Enum: []filament.EnumOption{
				{Value: authInstanceProfile, Label: "Instance Profile"},
				{Value: authIAMCredentials, Label: "IAM Credentials"},
			}},
			{Name: "access_key_id", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "AWS access key ID."},
			{Name: "secret_access_key", Type: filament.FieldSecret, Required: true, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "AWS secret access key."},
			{Name: "session_token", Type: filament.FieldSecret, Scope: filament.ScopeConnection, VisibleWhen: iamCredentials, Help: "Optional AWS session token for temporary credentials."},
			{Name: "prefix", Type: filament.FieldString, Scope: filament.ScopePipeline, Help: "Folder for this pipeline's tables in the bucket or directory. Each resource is a Delta table in its own folder beneath it. Empty defaults to the normalized source connection name."},
			{Name: "commit_interval", Type: filament.FieldDuration, Default: "1m", Scope: filament.ScopePipeline, Help: "How often a continuous run commits to the tables."},
		}},
		SchemaField: "prefix",
		Types:       typeProfile,
		Capabilities: filament.SinkCapabilities{
			ReusableSession:        true,
			Schematized:            true,
			PreferredBatchRows:     100_000,
			PreferredBatchBytes:    preferredBatchBytes,
			PreferredEpochBoundary: new(commitBoundary(defaultCommitInterval)),
			WritePolicies: commitDurableCapabilities(
				filament.IngestionFullReplace,
				filament.IngestionFullAppend,
				filament.IngestionCDCAppend,
			),
		},
	}
}

func commitDurableCapabilities(types ...filament.IngestionType) []filament.WritePolicyCapability {
	capabilities := filament.WriteCapabilities(types...)
	for i := range capabilities {
		capabilities[i].Durability = filament.DurabilityAfterCommit
		capabilities[i].Atomicity = filament.AtomicityResource
	}
	return capabilities
}

// EpochBoundary sets a continuous run's commit cadence from commit_interval.
func (s *Sink) EpochBoundary(cfg filament.Config) (filament.Boundary, error) {
	interval, err := commitInterval(cfg)
	if err != nil {
		return filament.Boundary{}, errorf("%w", err)
	}
	return commitBoundary(interval), nil
}

// commitBoundary ends an epoch, and so a table version, at the interval or
// when the epoch has written epochBytes.
func commitBoundary(interval time.Duration) filament.Boundary {
	return filament.Boundary{
		MaxRecords: 1_000_000,
		MaxBytes:   epochBytes,
		MaxWait:    interval,
		MaxAge:     interval,
	}
}
