//go:build integration

package zerobus_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/databricks/zerobus"
	"github.com/galaxy-io/filament/rowmodel"
)

// Integration test for the Databricks Zerobus sink against a real workspace.
// It is gated behind the `integration` build tag and skips unless the workspace
// credentials are supplied via environment variables:
//
//	DBZ_WORKSPACE_URL     https://<workspace>.cloud.databricks.com
//	DBZ_ZEROBUS_ENDPOINT  <workspace-id>.zerobus.<region>.cloud.databricks.com
//	DBZ_CLIENT_ID         service-principal application id
//	DBZ_CLIENT_SECRET     service-principal secret
//	DBZ_CATALOG           Unity Catalog catalog
//	DBZ_SCHEMA            schema
//	DBZ_WAREHOUSE_ID      SQL warehouse id (enables create_table)
//
// With DBZ_WAREHOUSE_ID set the test auto-creates a uniquely named table, so it
// leaves the workspace in a clean, discoverable state. Verify the row count in
// Databricks after the run.
func TestZerobusIngestIntegration(t *testing.T) {
	env := func(k string) string { return os.Getenv(k) }
	for _, k := range []string{"DBZ_WORKSPACE_URL", "DBZ_ZEROBUS_ENDPOINT", "DBZ_CLIENT_ID", "DBZ_CLIENT_SECRET", "DBZ_CATALOG", "DBZ_SCHEMA"} {
		if env(k) == "" {
			t.Skipf("skipping: %s not set", k)
		}
	}

	resource := fmt.Sprintf("filament_zerobus_it_%d", time.Now().Unix())
	cfg := map[string]any{
		"workspace_url":    env("DBZ_WORKSPACE_URL"),
		"zerobus_endpoint": env("DBZ_ZEROBUS_ENDPOINT"),
		"client_id":        env("DBZ_CLIENT_ID"),
		"client_secret":    env("DBZ_CLIENT_SECRET"),
		"catalog":          env("DBZ_CATALOG"),
		"schema":           env("DBZ_SCHEMA"),
	}
	if wh := env("DBZ_WAREHOUSE_ID"); wh != "" {
		cfg["warehouse_id"] = wh
		cfg["create_table"] = true
	} else {
		t.Log("DBZ_WAREHOUSE_ID not set; the target table must already exist")
		if tbl := env("DBZ_TABLE"); tbl != "" {
			resource = tbl
		}
	}

	rs := rowmodel.Schema{
		Resource: resource,
		Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64, Nullable: true},
			{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
			{Name: "amount", Logical: rowmodel.LogicalFloat64, Nullable: true},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	sink := zerobus.New()
	run := filament.RunSpec{
		Run:           filament.RunID("integration"),
		Sink:          filament.Ref{Connector: "databrickszerobus", Config: cfg},
		WritePolicies: map[string]filament.WritePolicy{"": filament.WritePolicyForIngestion(filament.IngestionFullAppend)},
	}
	if err := sink.TestConnection(ctx, filament.NewConfig(cfg)); err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if err := sink.Open(ctx, run); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := sink.EnsureSchema(ctx, resource, rs); err != nil {
		_ = sink.Abort(ctx)
		t.Fatalf("EnsureSchema: %v", err)
	}

	batch := buildIntegrationBatch(t, rs)
	defer batch.Release()
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = resource
	receipt, err := sink.Apply(ctx, batch, filament.ApplyOptions{Policy: policy})
	if err != nil {
		_ = sink.Abort(ctx)
		t.Fatalf("Apply: %v", err)
	}
	if receipt.Rows != 3 {
		t.Fatalf("receipt.Rows = %d, want 3", receipt.Rows)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	t.Logf("ingested 3 rows into %s.%s.%s", env("DBZ_CATALOG"), env("DBZ_SCHEMA"), resource)
}

// buildIntegrationBatch builds a three-row Arrow batch matching rs for the integration test.
func buildIntegrationBatch(t *testing.T, rs rowmodel.Schema) *arrowbatch.Batch {
	t.Helper()
	schema := arrowbatch.Schema(rs)
	rb := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer rb.Release()
	rb.Field(0).(*array.Int64Builder).AppendValues([]int64{1, 2, 3}, nil)
	rb.Field(1).(*array.StringBuilder).AppendValues([]string{"alice", "bob", "carol"}, nil)
	rb.Field(2).(*array.Float64Builder).AppendValues([]float64{10.5, 20.25, 30.0}, nil)
	b := arrowbatch.NewBatch(rb.NewRecord(), arrowbatch.Operations{})
	b.Resource = rs.Resource
	return b
}

// TestZerobusExactlyOnceIntegration drives the exactly_once path against a real
// workspace through the window it exists for. Epoch 2 lands and its evidence
// is lost, as when a worker stops after Commit and before certification. The
// replay resumes from epoch 1's evidence with the same rows in other batches,
// and the table must end with every id once. Needs DBZ_WAREHOUSE_ID to create
// the table. Count the ids in Databricks after the run.
func TestZerobusExactlyOnceIntegration(t *testing.T) {
	env := func(k string) string { return os.Getenv(k) }
	for _, k := range []string{"DBZ_WORKSPACE_URL", "DBZ_ZEROBUS_ENDPOINT", "DBZ_CLIENT_ID", "DBZ_CLIENT_SECRET", "DBZ_CATALOG", "DBZ_SCHEMA", "DBZ_WAREHOUSE_ID"} {
		if env(k) == "" {
			t.Skipf("skipping: %s not set", k)
		}
	}
	resource := fmt.Sprintf("filament_zerobus_eos_%d", time.Now().Unix())
	cfg := map[string]any{
		"workspace_url":    env("DBZ_WORKSPACE_URL"),
		"zerobus_endpoint": env("DBZ_ZEROBUS_ENDPOINT"),
		"client_id":        env("DBZ_CLIENT_ID"),
		"client_secret":    env("DBZ_CLIENT_SECRET"),
		"catalog":          env("DBZ_CATALOG"),
		"schema":           env("DBZ_SCHEMA"),
		"warehouse_id":     env("DBZ_WAREHOUSE_ID"),
		"create_table":     true,
		"delivery":         "exactly_once",
	}
	rs := rowmodel.Schema{Resource: resource, Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "day", Logical: rowmodel.LogicalDate, Nullable: true},
		{Name: "at", Logical: rowmodel.LogicalTimestampTZ, Nullable: true},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2, Nullable: true},
		{Name: "ratio", Logical: rowmodel.LogicalFloat64, Nullable: true},
		{Name: "flag", Logical: rowmodel.LogicalBool, Nullable: true},
		{Name: "small", Logical: rowmodel.LogicalInt16, Nullable: true},
		{Name: "count", Logical: rowmodel.LogicalInt32, Nullable: true},
		{Name: "f", Logical: rowmodel.LogicalFloat32, Nullable: true},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "raw", Logical: rowmodel.LogicalBytes, Nullable: true},
		{Name: "at_ntz", Logical: rowmodel.LogicalTimestamp, Nullable: true},
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	run := filament.RunSpec{
		Run:           filament.RunID("integration-eos"),
		Sink:          filament.Ref{Connector: "databrickszerobus", Config: cfg},
		WritePolicies: map[string]filament.WritePolicy{"": filament.WritePolicyForIngestion(filament.IngestionFullAppend)},
		Options:       filament.RunOptions{Execution: filament.ExecutionContinuous},
	}
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	policy.Resource = resource
	// epoch writes ids in batches of sizes on a fresh sink, as a continuous run
	// does for each epoch, and returns the evidence it reported.
	epoch := func(certified map[string]filament.ResumedEvidence, from int64, sizes ...int) map[string]filament.ResumedEvidence {
		t.Helper()
		sink := zerobus.New()
		if err := sink.Open(ctx, run); err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = sink.Close(ctx) }()
		if err := sink.EnsureSchema(ctx, resource, rs); err != nil {
			t.Fatalf("EnsureSchema: %v", err)
		}
		if err := sink.ResumeEvidence(ctx, certified); err != nil {
			t.Fatalf("ResumeEvidence: %v", err)
		}
		if err := sink.Begin(ctx); err != nil {
			t.Fatalf("Begin: %v", err)
		}
		for i, size := range sizes {
			b := eosBatch(t, rs, from, size)
			b.Seq = uint64(i + 1)
			from += int64(size)
			if _, err := sink.Apply(ctx, b, filament.ApplyOptions{Policy: policy}); err != nil {
				b.Release()
				t.Fatalf("Apply: %v", err)
			}
			b.Release()
		}
		evidence, err := sink.Evidence()
		if err != nil {
			t.Fatalf("Evidence: %v", err)
		}
		if err := sink.Commit(ctx); err != nil {
			t.Fatalf("Commit: %v", err)
		}
		out := map[string]filament.ResumedEvidence{}
		for destination, e := range evidence {
			out[destination] = filament.ResumedEvidence{Evidence: e, Repeats: true}
			t.Logf("evidence %s", e.Payload)
		}
		return out
	}
	stream := func(evidence map[string]filament.ResumedEvidence) (id string, offset int64) {
		t.Helper()
		var e struct {
			Stream string `json:"stream"`
			Offset int64  `json:"offset"`
		}
		if err := json.Unmarshal(evidence[resource].Evidence.Payload, &e); err != nil {
			t.Fatalf("evidence: %v", err)
		}
		return e.Stream, e.Offset
	}
	certified := epoch(nil, 1, 3)       // ids 1-3, certified
	_ = epoch(certified, 4, 3)          // ids 4-6 land, certification lost
	replay := epoch(certified, 4, 1, 4) // replay ids 4-8 in other batches
	first, _ := stream(certified)
	// Offsets count from 0, so ids 1-8 end at offset 7 on the same stream.
	if id, offset := stream(replay); id != first || offset != 7 {
		t.Fatalf("replay evidence = stream %s offset %d, want stream %s offset 7", id, offset, first)
	}
	// Version 2 is a stream of protobuf records.
	if v := replay[resource].Evidence.Version; v != 2 {
		t.Fatalf("replay evidence version = %d, want 2", v)
	}
	t.Logf("expect ids 1-8 once each in %s.%s.%s, with day null for ids 4 and 8", env("DBZ_CATALOG"), env("DBZ_SCHEMA"), resource)
}

// eosBatch builds n rows with ids from first on, one column of each type the
// sink maps. Every third ratio is NaN or infinity, and every fourth day is
// null, which leaves its field out of the record.
func eosBatch(t *testing.T, rs rowmodel.Schema, first int64, n int) *arrowbatch.Batch {
	t.Helper()
	rb := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(rs))
	defer rb.Release()
	for i := range int64(n) {
		rb.Field(0).(*array.Int64Builder).Append(first + i)
		if (first+i)%4 == 0 {
			rb.Field(1).AppendNull()
		} else {
			rb.Field(1).(*array.Date32Builder).Append(arrow.Date32(20432))
		}
		rb.Field(2).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000000))
		rb.Field(3).(*array.Decimal128Builder).Append(decimal128.FromI64(1234 + first + i))
		rb.Field(4).(*array.Float64Builder).Append([]float64{0.5, math.NaN(), math.Inf(-1)}[(first+i)%3])
		rb.Field(5).(*array.BooleanBuilder).Append((first+i)%2 == 0)
		rb.Field(6).(*array.Int16Builder).Append(int16(-(first + i)))
		rb.Field(7).(*array.Int32Builder).Append(int32(first + i))
		rb.Field(8).(*array.Float32Builder).Append(float32(first+i) / 4)
		rb.Field(9).(*array.StringBuilder).Append(fmt.Sprintf("user %d", first+i))
		rb.Field(10).(*array.BinaryBuilder).Append([]byte{byte(first + i), 0})
		rb.Field(11).(*array.TimestampBuilder).Append(arrow.Timestamp(1765400000000000 + first + i))
	}
	b := arrowbatch.NewBatch(rb.NewRecord(), arrowbatch.Operations{})
	b.Resource = rs.Resource
	return b
}
