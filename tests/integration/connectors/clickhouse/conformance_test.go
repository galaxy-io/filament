//go:build integration

package clickhouse_test

import (
	"database/sql"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/conform"
	sink "github.com/galaxy-io/filament/connectors/clickhouse/sink"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/tests/internal/testutil"
	"github.com/galaxy-io/filament/tests/testcontainers"
)

func TestLiveColumnFit(t *testing.T) {
	ctx := t.Context()
	server := testcontainers.ClickHouse(t)
	db, err := sql.Open("clickhouse", server.DSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(ctx, "CREATE TABLE default.fitting (id Int64, amount Nullable(Decimal(8,2)), at DateTime64(3,'UTC'), wall DateTime64(6,'Europe/Berlin'), instant DateTime('Europe/Berlin'), plain DateTime, label FixedString(2), d Nullable(Date), dt Nullable(DateTime)) ENGINE=MergeTree ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	s := sink.New()
	policy := filament.WritePolicyForIngestion(filament.IngestionFullAppend)
	err = s.Open(ctx, filament.RunSpec{Run: "live", Sink: filament.Ref{Config: map[string]any{"connection_method": "url", "dsn": server.DSN}}, WritePolicies: map[string]filament.WritePolicy{"fitting": policy}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close(ctx) }()
	live, err := s.DestinationColumns(ctx, "fitting")
	if err != nil {
		t.Fatal(err)
	}
	ranges := rowmodel.Schema{Resource: "fitting", Fields: []rowmodel.Field{
		{Name: "d", Logical: rowmodel.LogicalDate, Nullable: true},
		{Name: "dt", Logical: rowmodel.LogicalTimestamp, Nullable: true},
	}}
	rangePlan, err := conform.Compile(ranges, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	const last = int64(1<<32-1) * 1_000_000
	bounds := testutil.BuildBatch("fitting", ranges, [][]any{
		{int32(-1), int64(-1_000_000)}, {int32(0), int64(0)}, {int32(65535), last}, {int32(65536), last + 1_000_000},
	}, nil)
	defer bounds.Release()
	fit, counts, err := rangePlan.Apply(nil, bounds.Rows())
	if err != nil {
		t.Fatal(err)
	}
	defer fit.Release()
	for _, col := range fit.Columns() {
		if col.NullN() != 2 || col.IsValid(0) || col.IsValid(3) || len(counts) != 2 {
			t.Fatalf("bounds %v %v", fit, counts)
		}
	}

	model := rowmodel.Schema{Resource: "fitting", PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 3, Nullable: true},
		{Name: "at", Logical: rowmodel.LogicalTimestamp},
		{Name: "wall", Logical: rowmodel.LogicalTimestamp},
		{Name: "instant", Logical: rowmodel.LogicalTimestampTZ},
		{Name: "plain", Logical: rowmodel.LogicalTimestamp},
		{Name: "label", Logical: rowmodel.LogicalString},
	}}
	plan, err := conform.Compile(model, conform.Profile{}, s.Spec().Types, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSchema(ctx, "fitting", plan.Schema()); err != nil {
		t.Fatal(err)
	}
	if err := s.Begin(ctx); err != nil {
		t.Fatal(err)
	}
	raw := testutil.BuildBatch("fitting", model, [][]any{{int64(1), decimal128.FromI64(1235), int64(1704067200123456), int64(1704067200123456), int64(1704067200123456), int64(1704067200123456), "abc"}}, nil)
	defer raw.Release()
	rows, changes, err := plan.Apply(nil, raw.Rows())
	if err != nil {
		t.Fatal(err)
	}
	batch := raw.WithRows(rows)
	defer batch.Release()
	if len(changes) != 5 {
		t.Fatalf("changes: %v", changes)
	}
	if _, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: policy}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var amount string
	var millis, wall, instant int64
	var label string
	if err := db.QueryRowContext(ctx, "SELECT toString(amount), toUnixTimestamp64Milli(at), toUnixTimestamp64Micro(wall), toInt64(toUnixTimestamp(instant)), label FROM default.fitting").Scan(&amount, &millis, &wall, &instant, &label); err != nil {
		t.Fatal(err)
	}
	if wall != 1704063600123456 || instant != 1704067200 || label != "ab" {
		t.Fatalf("wall %d instant %d label %q", wall, instant, label)
	}

	if amount != "1.24" || millis != 1704067200123 {
		t.Fatalf("got %s at %d", amount, millis)
	}
}
