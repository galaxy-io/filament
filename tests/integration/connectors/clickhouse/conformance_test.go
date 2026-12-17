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
	_, err = db.ExecContext(ctx, "CREATE TABLE default.fitting (id Int64, amount Nullable(Decimal(8,2)), at DateTime64(3,'UTC')) ENGINE=MergeTree ORDER BY id")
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
	model := rowmodel.Schema{Resource: "fitting", PrimaryKey: []string{"id"}, Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "amount", Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 3, Nullable: true}, {Name: "at", Logical: rowmodel.LogicalTimestamp}}}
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
	raw := testutil.BuildBatch("fitting", model, [][]any{{int64(1), decimal128.FromI64(1235), int64(1704067200123456)}}, nil)
	defer raw.Release()
	rows, changes, err := plan.Apply(nil, raw.Rows())
	if err != nil {
		t.Fatal(err)
	}
	batch := raw.WithRows(rows)
	defer batch.Release()
	if len(changes) != 2 {
		t.Fatalf("changes: %v", changes)
	}
	if _, err := s.Apply(ctx, batch, filament.ApplyOptions{Policy: policy}); err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var amount string
	var millis int64
	if err := db.QueryRowContext(ctx, "SELECT toString(amount), toUnixTimestamp64Milli(at) FROM default.fitting").Scan(&amount, &millis); err != nil {
		t.Fatal(err)
	}
	if amount != "1.24" || millis != 1704067200123 {
		t.Fatalf("got %s at %d", amount, millis)
	}
}
