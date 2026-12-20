package sink

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

type mockSQS struct {
	batches [][]types.SendMessageBatchRequestEntry
	sendFn  func(call int, entries []types.SendMessageBatchRequestEntry) (*sqs.SendMessageBatchOutput, error)
}

func (m *mockSQS) ListQueues(context.Context, *sqs.ListQueuesInput, ...func(*sqs.Options)) (*sqs.ListQueuesOutput, error) {
	return &sqs.ListQueuesOutput{}, nil
}

func (m *mockSQS) GetQueueAttributes(context.Context, *sqs.GetQueueAttributesInput, ...func(*sqs.Options)) (*sqs.GetQueueAttributesOutput, error) {
	return &sqs.GetQueueAttributesOutput{}, nil
}

func (m *mockSQS) SendMessageBatch(_ context.Context, in *sqs.SendMessageBatchInput, _ ...func(*sqs.Options)) (*sqs.SendMessageBatchOutput, error) {
	call := len(m.batches)
	copied := append([]types.SendMessageBatchRequestEntry(nil), in.Entries...)
	m.batches = append(m.batches, copied)
	if m.sendFn != nil {
		return m.sendFn(call, copied)
	}
	succ := make([]types.SendMessageBatchResultEntry, len(copied))
	for i, e := range copied {
		succ[i] = types.SendMessageBatchResultEntry{Id: e.Id, MessageId: aws.String(fmt.Sprintf("msg-%d-%d", call, i))}
	}
	return &sqs.SendMessageBatchOutput{Successful: succ}, nil
}

func buildTestBatch(t *testing.T, resource string, count int, withGroupCol bool, ops []filament.Operation) *arrowbatch.Batch {
	t.Helper()
	fields := []arrow.Field{
		{Name: rowmodel.EventIDField, Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: false},
	}
	if withGroupCol {
		fields = append(fields, arrow.Field{Name: "tenant_key", Type: arrow.BinaryTypes.String, Nullable: true})
	}
	schema := arrow.NewSchema(fields, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()

	for i := range count {
		b.Field(0).(*array.StringBuilder).Append(fmt.Sprintf("evt-%d", i))
		b.Field(1).(*array.StringBuilder).Append(fmt.Sprintf("row-%d", i))
		if withGroupCol {
			b.Field(2).(*array.StringBuilder).Append(fmt.Sprintf("grp-%d", i%2))
		}
	}
	rec := b.NewRecordBatch()
	var batchOps arrowbatch.Operations
	if len(ops) > 0 {
		batchOps = arrowbatch.NewOperations(ops)
	}
	batch := arrowbatch.NewBatch(rec, batchOps)
	batch.Resource = resource
	return batch
}

func TestApplyStandardQueueBatchSplitting(t *testing.T) {
	mock := &mockSQS{}
	s := New()
	s.client = mock
	s.cfg = config{
		queueURL:   "https://sqs.us-east-1.amazonaws.com/123456789012/events",
		isFIFO:     false,
		maxRetries: 2,
		timeout:    5 * time.Second,
	}
	s.lifecycle.Open()

	batch := buildTestBatch(t, "orders", 15, false, nil)
	defer batch.Release()

	policy := filament.WritePolicy{Capability: filament.WritePolicyCapability{
		Mode:       filament.WriteAppend,
		AcceptsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete},
	}}

	if err := s.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.Apply(context.Background(), batch, filament.ApplyOptions{Policy: policy})
	if err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if err := s.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	if receipt.Rows != 15 {
		t.Errorf("receipt.Rows = %d, want 15", receipt.Rows)
	}
	if receipt.EncodedCRC == nil {
		t.Error("expected non-nil EncodedCRC")
	}
	if len(mock.batches) != 2 || len(mock.batches[0]) != 10 || len(mock.batches[1]) != 5 {
		t.Fatalf("unexpected batch split: got %d batches", len(mock.batches))
	}
	first := mock.batches[0][0]
	if first.MessageGroupId != nil || first.MessageDeduplicationId != nil {
		t.Error("standard queue entries must not set FIFO group or deduplication IDs")
	}
	if got := aws.ToString(first.MessageAttributes["filament_resource"].StringValue); got != "orders" {
		t.Errorf("filament_resource = %q, want orders", got)
	}
	if got := aws.ToString(first.MessageAttributes["filament_operation"].StringValue); got != "insert" {
		t.Errorf("filament_operation = %q, want insert", got)
	}
}

func TestApplyFIFOQueueOrderingAndPartialRetry(t *testing.T) {
	mock := &mockSQS{}
	// 4 rows alternating grp-0 and grp-1:
	// Call 0 packs [0 (grp-0), 1 (grp-1)]. Entry 0 is throttled, entry 1 succeeds.
	// Call 1 must retry ONLY entry 0 (grp-0) BEFORE [2 (grp-0), 3 (grp-1)] are sent.
	mock.sendFn = func(call int, entries []types.SendMessageBatchRequestEntry) (*sqs.SendMessageBatchOutput, error) {
		seen := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			gid := aws.ToString(e.MessageGroupId)
			if _, dup := seen[gid]; dup {
				t.Fatalf("call %d packed multiple entries for FIFO group %q in one batch", call, gid)
			}
			seen[gid] = struct{}{}
		}
		if call == 0 {
			return &sqs.SendMessageBatchOutput{
				Successful: []types.SendMessageBatchResultEntry{{Id: entries[1].Id, MessageId: aws.String("ok")}},
				Failed: []types.BatchResultErrorEntry{{
					Id:          entries[0].Id,
					Code:        aws.String("RequestThrottled"),
					Message:     aws.String("Rate exceeded"),
					SenderFault: true,
				}},
			}, nil
		}
		succ := make([]types.SendMessageBatchResultEntry, len(entries))
		for i, e := range entries {
			succ[i] = types.SendMessageBatchResultEntry{Id: e.Id, MessageId: aws.String("ok")}
		}
		return &sqs.SendMessageBatchOutput{Successful: succ}, nil
	}

	s := New()
	s.client = mock
	s.namespace = `["t1","p1","c1"]`
	s.cfg = config{
		queueURL:       "https://sqs.us-east-1.amazonaws.com/123456789012/events.fifo",
		isFIFO:         true,
		messageGroupID: "{resource}",
		groupIDField:   "tenant_key",
		maxRetries:     3,
		timeout:        5 * time.Second,
	}
	s.lifecycle.Open()

	ops := []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpUpdate, filament.OpDelete}
	batch := buildTestBatch(t, "orders", 4, true, ops)
	defer batch.Release()

	policy := filament.WritePolicy{Capability: filament.WritePolicyCapability{
		Mode:       filament.WriteAppend,
		AcceptsOps: []filament.Operation{filament.OpInsert, filament.OpUpdate, filament.OpDelete},
	}}
	if err := s.Begin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(context.Background(), batch, filament.ApplyOptions{Policy: policy}); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	if len(mock.batches) != 3 {
		t.Fatalf("expected 3 SendMessageBatch calls (chunk1, retry, chunk2), got %d", len(mock.batches))
	}
	if len(mock.batches[0]) != 2 {
		t.Fatalf("expected chunk1 to pack 2 entries (1 per group), got %d", len(mock.batches[0]))
	}
	if len(mock.batches[1]) != 1 || aws.ToString(mock.batches[1][0].Id) != "0" {
		t.Fatalf("expected second call to retry only throttled entry '0' before chunk2, got %+v", mock.batches[1])
	}
	if len(mock.batches[2]) != 2 || aws.ToString(mock.batches[2][0].Id) != "2" {
		t.Fatalf("expected third call to send remaining 2 entries starting at '2', got %+v", mock.batches[2])
	}
	if got := aws.ToString(mock.batches[0][0].MessageGroupId); got != "grp-0" {
		t.Errorf("MessageGroupId = %q, want grp-0 from group_id_field", got)
	}
	if got := aws.ToString(mock.batches[0][0].MessageDeduplicationId); len(got) != 64 {
		t.Errorf("expected 64-char SHA-256 MessageDeduplicationId, got %q", got)
	}
	if got := aws.ToString(mock.batches[2][1].MessageAttributes["filament_operation"].StringValue); got != "delete" {
		t.Errorf("last row filament_operation = %q, want delete", got)
	}
}

func TestEncodeRejectsOversizedRow(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "blob", Type: arrow.BinaryTypes.String, Nullable: false}}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	b.Field(0).(*array.StringBuilder).Append(strings.Repeat("a", maxMessageBytes))
	rec := b.NewRecordBatch()
	batch := arrowbatch.NewBatch(rec, arrowbatch.Operations{})
	batch.Resource = "orders"
	defer batch.Release()

	s := New()
	s.cfg = config{queueURL: "https://sqs.us-east-1.amazonaws.com/123/q"}
	if _, _, err := s.encode(batch); err == nil || !strings.Contains(err.Error(), "exceeds maximum SQS message size") {
		t.Fatalf("expected oversized error, got %v", err)
	}
}

func TestNonRetryableSenderFaultFailsImmediately(t *testing.T) {
	mock := &mockSQS{
		sendFn: func(int, []types.SendMessageBatchRequestEntry) (*sqs.SendMessageBatchOutput, error) {
			return &sqs.SendMessageBatchOutput{
				Failed: []types.BatchResultErrorEntry{{
					Id:          aws.String("0"),
					Code:        aws.String("InvalidMessageContents"),
					Message:     aws.String("Invalid characters"),
					SenderFault: true,
				}},
			}, nil
		},
	}
	s := New()
	s.client = mock
	s.cfg = config{queueURL: "https://sqs.us-east-1.amazonaws.com/123/q", maxRetries: 5, timeout: 5 * time.Second}
	s.lifecycle.Open()

	batch := buildTestBatch(t, "orders", 1, false, nil)
	defer batch.Release()
	policy := filament.WritePolicy{Capability: filament.WritePolicyCapability{
		Mode:       filament.WriteAppend,
		AcceptsOps: []filament.Operation{filament.OpInsert},
	}}
	_ = s.Begin(context.Background())
	_, err := s.Apply(context.Background(), batch, filament.ApplyOptions{Policy: policy})
	if err == nil || !strings.Contains(err.Error(), "InvalidMessageContents") {
		t.Fatalf("expected InvalidMessageContents error, got %v", err)
	}
	if len(mock.batches) != 1 {
		t.Fatalf("expected 1 call without retries on non-retryable fault, got %d", len(mock.batches))
	}
}

func TestSubmittedBatchFailureMarksUncertain(t *testing.T) {
	mock := &mockSQS{
		sendFn: func(int, []types.SendMessageBatchRequestEntry) (*sqs.SendMessageBatchOutput, error) {
			return nil, errors.New("connection reset by peer")
		},
	}
	s := New()
	s.client = mock
	s.cfg = config{queueURL: "https://sqs.us-east-1.amazonaws.com/123/q", maxRetries: 0, timeout: 5 * time.Second}
	s.lifecycle.Open()

	batch := buildTestBatch(t, "orders", 1, false, nil)
	defer batch.Release()
	policy := filament.WritePolicy{Capability: filament.WritePolicyCapability{
		Mode:       filament.WriteAppend,
		AcceptsOps: []filament.Operation{filament.OpInsert},
	}}
	_ = s.Begin(context.Background())
	if _, err := s.Apply(context.Background(), batch, filament.ApplyOptions{Policy: policy}); err == nil {
		t.Fatal("expected Apply error")
	}
	if closeErr := s.Close(context.Background()); closeErr == nil || !strings.Contains(closeErr.Error(), "destination quiescence is unproven") {
		t.Fatalf("expected uncertain Close error after submitted batch failure, got %v", closeErr)
	}
}

func TestFIFOIdenticalRowsWithoutEventIDGetDistinctDedupIDs(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: false},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	b.Field(0).(*array.StringBuilder).Append("same-payload")
	b.Field(0).(*array.StringBuilder).Append("same-payload")
	rec := b.NewRecordBatch()
	batch := arrowbatch.NewBatch(rec, arrowbatch.Operations{})
	batch.Resource = "orders"
	batch.Seq = 42
	defer batch.Release()

	s := New()
	s.namespace = `["t1","p1","c1"]`
	s.cfg = config{
		queueURL:       "https://sqs.us-east-1.amazonaws.com/123456789012/events.fifo",
		isFIFO:         true,
		messageGroupID: "{resource}",
	}
	entries, _, err := s.encode(batch)
	if err != nil {
		t.Fatalf("encode() error = %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	id0 := aws.ToString(entries[0].entry.MessageDeduplicationId)
	id1 := aws.ToString(entries[1].entry.MessageDeduplicationId)
	if id0 == "" || id0 == id1 {
		t.Fatalf("expected distinct MessageDeduplicationId for identical rows without event ID, got %q and %q", id0, id1)
	}

	// Verify identical rows at the same batch seq and row index across distinct partitions do not collide.
	b2 := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b2.Release()
	b2.Field(0).(*array.StringBuilder).Append("same-payload")
	rec2 := b2.NewRecordBatch()
	batch2 := arrowbatch.NewBatch(rec2, arrowbatch.Operations{})
	batch2.Resource = "orders"
	batch2.Seq = 42
	batch2.Part = 1
	defer batch2.Release()

	entries2, _, err := s.encode(batch2)
	if err != nil {
		t.Fatalf("encode(batch2) error = %v", err)
	}
	partID := aws.ToString(entries2[0].entry.MessageDeduplicationId)
	if partID == "" || partID == id0 {
		t.Fatalf("expected distinct MessageDeduplicationId across partitions, got %q and %q", id0, partID)
	}
}

func TestEncodeRejectsInvalidGroupIDField(t *testing.T) {
	schema := arrow.NewSchema([]arrow.Field{
		{Name: "grp", Type: arrow.BinaryTypes.String, Nullable: false},
	}, nil)
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	b.Field(0).(*array.StringBuilder).Append("bad group")
	rec := b.NewRecordBatch()
	batch := arrowbatch.NewBatch(rec, arrowbatch.Operations{})
	batch.Resource = "orders"
	defer batch.Release()

	s := New()
	s.cfg = config{
		queueURL:       "https://sqs.us-east-1.amazonaws.com/123456789012/events.fifo",
		isFIFO:         true,
		messageGroupID: "{resource}",
		groupIDField:   "grp",
	}
	if _, _, err := s.encode(batch); err == nil || !strings.Contains(err.Error(), "non-whitespace ASCII") {
		t.Fatalf("expected invalid group_id_field error, got %v", err)
	}
}
