//go:build integration

package evolution_test

import (
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/pipeline"
	testcontainers "github.com/galaxy-io/filament/tests/testcontainers"
)

func TestPostgresQuarantineIsDurableBeforeBatchProgress(t *testing.T) {
	pg := testcontainers.SharedPostgres(t)
	ctx, sink, spec, ns := driftSink(t, pg, "", filament.IngestionFullAppend, false)
	if totals, err := sink.SummarizeQuarantine(ctx, spec.Run); err != nil || totals == nil || len(totals) != 0 {
		t.Fatalf("summary before table creation: %v (%v)", totals, err)
	}
	model := driftModel()
	if err := sink.EnsureSchema(ctx, "items", model); err != nil {
		t.Fatal(err)
	}
	if err := sink.Begin(ctx); err != nil {
		t.Fatal(err)
	}

	var written int64
	p := pipeline.New(pipeline.Config{
		Sink: sink, Run: spec.Run, WritePolicies: spec.WritePolicies, RowQuarantineLimit: 1,
		Emit: func(f events.Fact) {
			if batch, ok := f.Data.(events.BatchWrittenEvent); ok {
				written += batch.Records
			}
		},
	})
	p.Start(ctx)
	writer, err := p.Records().Builder("items", 0, model)
	if err != nil {
		t.Fatal(err)
	}
	for i, value := range []string{"has\x00nul", "good"} {
		writer.Int64(int64(i + 1))
		writer.String(value)
		if err := writer.EndRow(filament.RowMeta{}); err != nil {
			t.Fatal(err)
		}
	}
	p.CloseIngest(nil)
	if err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if counts := p.RowQuarantine(); len(counts) != 1 || counts[0].Records != 1 {
		t.Fatalf("confirmed quarantine writes = %v", counts)
	}
	// A separate database session can already see the quarantined row, even
	// though the runner has not called Commit.
	table := pgx.Identifier{ns, filament.QuarantineTable}.Sanitize()
	var keyJSON, rowJSON, id string
	if err := pg.Pool().QueryRow(ctx, "SELECT id, primary_key_json, row_json FROM "+table).Scan(&id, &keyJSON, &rowJSON); err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(rowJSON), &row); err != nil || row["name"] != "has\x00nul" || keyJSON != `{"id":1}` {
		t.Fatalf("stored row = %s, key = %s, error = %v", rowJSON, keyJSON, err)
	}
	if inserted, err := sink.WriteQuarantine(ctx, []filament.QuarantineEntry{{ID: id}}); err != nil || len(inserted) != 1 || inserted[0] {
		t.Fatalf("duplicate receipt = %v (%v)", inserted, err)
	}
	totals, err := sink.SummarizeQuarantine(ctx, spec.Run)
	if err != nil || len(totals) != 1 || totals[0] != (filament.RowQuarantineSummary{Resource: "items", Reason: "invalid_text", Records: 1}) {
		t.Fatalf("durable summary after replay: %v (%v)", totals, err)
	}
	var rejects, good int64
	if err := pg.Pool().QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&rejects); err != nil {
		t.Fatal(err)
	}
	if err := pg.Pool().QueryRow(ctx, "SELECT count(*) FROM "+items(ns)).Scan(&good); err != nil {
		t.Fatal(err)
	}
	if rejects != 1 || good != 1 || written != good {
		t.Fatalf("quarantined=%d good=%d reported=%d", rejects, good, written)
	}
	if err := sink.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Pool().Exec(ctx, "DELETE FROM "+table+" WHERE run_id = $1", string(spec.Run)); err != nil {
		t.Fatal(err)
	}
	if totals, err := sink.SummarizeQuarantine(ctx, spec.Run); err != nil || totals == nil || len(totals) != 0 {
		t.Fatalf("summary after removal: %v (%v)", totals, err)
	}
}
