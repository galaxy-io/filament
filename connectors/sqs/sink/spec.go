package sink

import (
	"github.com/galaxy-io/filament"
	jsonencoder "github.com/galaxy-io/filament/connectors/internal/json"
	"github.com/galaxy-io/filament/connectors/sqs/internal/client"
)

// Spec describes connection settings and bounded and streaming append policies.
func (*Sink) Spec() filament.SinkSpec {
	policies := filament.WriteCapabilities(filament.IngestionFullAppend, filament.IngestionIncrementalAppend, filament.IngestionCDCAppend)
	for i := range policies {
		policies[i].Atomicity = filament.AtomicityRecord
		policies[i].Durability = filament.DurabilityAfterApply
	}
	policies = append([]filament.WritePolicyCapability{{
		Mode:       filament.WriteAppend,
		AcceptsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete},
		Atomicity:  filament.AtomicityRecord,
		Durability: filament.DurabilityAfterApply,
	}}, policies...)
	return filament.SinkSpec{
		Name:         "sqs",
		DisplayName:  client.DisplayName,
		Version:      "1",
		IsPreview:    true,
		Types:        jsonencoder.TypeProfile(),
		DarkLogoURL:  client.DarkLogoURL,
		LightLogoURL: client.LightLogoURL,
		Description:  "Publish acknowledged JSON records to Amazon SQS Standard and FIFO queues in bounded or continuous runs, with best-effort FIFO deduplication.",
		Config: filament.ConfigSchema{Fields: append(client.Fields(), []filament.ConfigField{
			{Name: "queue_url", Type: filament.FieldString, Required: true, Scope: filament.ScopePipeline, Help: "Destination SQS queue URL. Queues ending in .fifo enable FIFO message group and deduplication IDs."},
			{Name: "message_group_id", Type: filament.FieldString, Default: "{resource}", Scope: filament.ScopePipeline, Help: "FIFO MessageGroupId template. {resource} or {{resource}} expands to the resource name, and {tenant} or {{tenant}} expands to the tenant ID. Ignored for Standard queues."},
			{Name: "group_id_field", Type: filament.FieldString, Scope: filament.ScopePipeline, Help: "Optional string column name whose non-empty value overrides message_group_id per row on FIFO queues for higher partition throughput."},
			{Name: "max_retries", Type: filament.FieldInt, Default: defaultMaxRetries, Scope: filament.ScopePipeline, Help: "Maximum retry attempts (0 through 20) for throttled or transient SendMessageBatch failures."},
			{Name: "publish_timeout", Type: filament.FieldString, Default: "30s", Scope: filament.ScopePipeline, Help: "Maximum wait duration for each SendMessageBatch request."},
		}...)},
		Capabilities: filament.SinkCapabilities{
			EncodedIntegrity:    true,
			PreferredBatchRows:  1000,
			PreferredBatchBytes: 4 << 20,
			WritePolicies:       policies,
			ReusableSession:     true,
		},
	}
}
