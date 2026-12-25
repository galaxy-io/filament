package iceberg

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/events"
	"github.com/galaxy-io/filament/pipeline"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestQuarantineDecimalAndReplay(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	env.schema = rowmodel.Schema{
		Resource: "events", PrimaryKey: []string{"id"},
		Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64},
			{Name: "amount", Logical: rowmodel.LogicalDecimal},
		},
	}
	policy := eventsPolicy(filament.IngestionFullUpsert)
	policy.Capability.Durability = filament.DurabilityAfterCommit
	policy.Checkpoint = filament.CheckpointAfterCommit
	for _, failCommit := range []bool{true, false, false} {
		sink := New()
		spec := filament.RunSpec{
			Run: "same-run", StartedAt: time.Now(), Resources: []string{"events"},
			Sink: filament.Ref{Config: env.cfg}, WritePolicies: map[string]filament.WritePolicy{"events": policy},
		}
		if err := sink.Open(ctx, spec); err != nil {
			t.Fatal(err)
		}
		if failCommit {
			sink.cat = &failingCatalog{Catalog: sink.cat, table: filament.QuarantineTable}
		}
		if err := sink.EnsureSchema(ctx, "events", env.schema); err != nil {
			t.Fatal(err)
		}
		if err := sink.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		p := pipeline.New(pipeline.Config{Sink: sink, Run: spec.Run, WritePolicies: spec.WritePolicies, RowQuarantineLimit: 3})
		p.Start(ctx)
		writer, err := p.Records().Builder("events", 0, env.schema)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range []struct {
			id    int64
			value string
		}{{0, "NaN"}, {1, "12.5"}, {2, "-Infinity"}, {0, "NaN"}} {
			writer.Int64(row.id)
			writer.String(row.value)
			if err := writer.EndRow(rowmodel.Meta{}); err != nil {
				t.Fatal(err)
			}
		}
		p.CloseIngest(nil)
		if err := p.Wait(); err != nil {
			t.Fatal(err)
		}
		summary := p.RowQuarantine()
		if len(summary) != 1 || summary[0] != (events.RowQuarantineSummary{Resource: "events", Reason: "invalid_decimal", Records: 3}) {
			t.Fatalf("quarantine summary = %+v", summary)
		}
		err = sink.Commit(ctx)
		if failCommit {
			if err == nil || !strings.Contains(err.Error(), "commit quarantine table failed") {
				t.Fatalf("unexpected commit error: %v", err)
			}
			if got := tableRows(t, env, "events"); got != 0 {
				t.Fatalf("good rows committed despite failed quarantine: %d", got)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if err := sink.Close(ctx); failCommit {
			if err == nil || !strings.Contains(err.Error(), "destination quiescence is unproven") {
				t.Fatalf("ambiguous quarantine commit closed cleanly: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if got := tableRows(t, env, "events"); got != 1 {
		t.Fatalf("good rows = %d, want 1", got)
	}
	if got := tableRows(t, env, filament.QuarantineTable); got != 3 {
		t.Fatalf("quarantined rows after replay = %d, want 3", got)
	}
}

func TestQuarantineRejectsOversizedDecimalExponents(t *testing.T) {
	for _, value := range []string{"1e1000000000", "1p1000000000", "-Inf"} {
		if _, err := parseDecimalText(value, 38, 9); err == nil {
			t.Errorf("%s unexpectedly fit in decimal(38,9)", value)
		}
	}
	if _, err := parseDecimalText("1e3", 38, 9); err != nil {
		t.Fatalf("representable scientific notation failed: %v", err)
	}
}
