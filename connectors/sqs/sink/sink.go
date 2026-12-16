// Package sink publishes append-only JSON records to Amazon SQS queues.
package sink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/sqs/internal/client"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

type sqsAPI interface {
	ListQueues(ctx context.Context, params *sqs.ListQueuesInput, optFns ...func(*sqs.Options)) (*sqs.ListQueuesOutput, error)
	GetQueueAttributes(ctx context.Context, params *sqs.GetQueueAttributesInput, optFns ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error)
	SendMessageBatch(ctx context.Context, params *sqs.SendMessageBatchInput, optFns ...func(*sqs.Options)) (*sqs.SendMessageBatchOutput, error)
}

// Sink serializes Apply calls, publishes JSON records in SQS batches, and
// never retains borrowed Arrow batches.
type Sink struct {
	mu        sync.Mutex
	client    sqsAPI
	cfg       config
	namespace string
	uncertain error
	lifecycle sinkstate.Lifecycle
}

// New returns a sink ready to open for one run.
func New() *Sink { return &Sink{} }

// Name identifies the registered sink.
func (*Sink) Name() string { return "sqs" }

var (
	_ filament.Sink              = (*Sink)(nil)
	_ filament.ConfigValidatable = (*Sink)(nil)
	_ filament.LiveValidatable   = (*Sink)(nil)
)

// TestConnection verifies AWS credentials, region, and endpoint reachability.
func (s *Sink) TestConnection(ctx context.Context, cfg filament.Config) error {
	if err := s.Validate(cfg); err != nil {
		return err
	}
	c, err := client.New(ctx, cfg)
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = c.ListQueues(probeCtx, &sqs.ListQueuesInput{MaxResults: aws.Int32(1)})
	if err != nil {
		return fmt.Errorf("sqs sink: connection probe: %w", err)
	}
	return nil
}

// Open validates configuration, verifies the destination SQS queue, and opens
// a write session.
func (s *Sink) Open(ctx context.Context, run filament.RunSpec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lifecycle.Opened() {
		return errors.New("sqs sink: already opened; create a new sink for another run")
	}
	cfg := filament.NewConfig(run.Sink.Config)
	if err := s.Validate(cfg); err != nil {
		return err
	}
	resolved, err := resolve(cfg, string(run.Tenant))
	if err != nil {
		return err
	}
	for _, policy := range run.WritePolicies {
		if policy.Capability.Mode != filament.WriteAppend {
			return errors.New("sqs sink: only append is supported")
		}
	}
	c, err := client.New(ctx, cfg)
	if err != nil {
		return err
	}
	probeCtx, cancel := context.WithTimeout(ctx, resolved.timeout)
	defer cancel()
	attrs, err := c.GetQueueAttributes(probeCtx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(resolved.queueURL),
		AttributeNames: []types.QueueAttributeName{types.QueueAttributeNameFifoQueue},
	})
	if err != nil {
		return fmt.Errorf("sqs sink: queue %q lookup: %w", resolved.queueURL, err)
	}
	if attrs.Attributes[string(types.QueueAttributeNameFifoQueue)] == "true" {
		resolved.isFIFO = true
	}

	namespace, _ := json.Marshal([]string{string(run.Tenant), run.PipelineID, run.SinkConnectionID})
	s.namespace = string(namespace)
	s.client = c
	s.cfg = resolved
	s.lifecycle.Open()
	return nil
}

func (s *Sink) fail(err error) error {
	s.lifecycle.Fail(err)
	return err
}

// Apply encodes rows as JSON and publishes them via SendMessageBatch.
func (s *Sink) Apply(ctx context.Context, b *arrowbatch.Batch, opts filament.ApplyOptions) (filament.WriteReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var empty filament.WriteReceipt
	if err := s.lifecycle.CheckApply(); err != nil {
		return empty, err
	}
	if err := ctx.Err(); err != nil {
		return empty, s.fail(err)
	}
	if opts.Policy.Capability.Mode != filament.WriteAppend {
		return empty, s.fail(errors.New("sqs sink: only append is supported"))
	}
	if b == nil || b.Rows() == nil {
		return empty, s.fail(errors.New("sqs sink: a record batch is required"))
	}
	if err := opts.Policy.ValidateBatch(b.Resource, b); err != nil {
		return empty, s.fail(err)
	}
	entries, acc, err := s.encode(b, time.Now())
	if err != nil {
		return empty, s.fail(err)
	}
	if err := s.publishMessages(ctx, entries); err != nil {
		return empty, s.fail(err)
	}
	encodedCRC := acc.crc
	return filament.WriteReceipt{
		URI:        s.cfg.queueURL,
		Rows:       b.NumRows(),
		Bytes:      acc.bytes,
		WriteCRC:   b.IntegrityCRC(),
		EncodedCRC: &encodedCRC,
	}, nil
}
