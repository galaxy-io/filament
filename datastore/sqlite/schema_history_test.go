package sqlite

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/datastore/sqlite/sqlcgen"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestSchemaHistoryStripsNativeDeclarations(t *testing.T) {
	s := NewMemory()
	defer s.Close()
	ctx := t.Context()
	if err := s.SaveRun(ctx, filament.RunState{Tenant: "one", Run: "run"}); err != nil {
		t.Fatal(err)
	}
	m := rowmodel.Schema{Resource: "orders", Fields: []rowmodel.Field{
		{Name: "label", Logical: rowmodel.LogicalString, Native: "varchar(42)"},
	}}
	revision := filament.SchemaRevision{Resource: m.Resource, Source: m, Before: m, Landed: m}
	if err := s.RecordSchema(ctx, "one", "run", 1, revision); err != nil {
		t.Fatal(err)
	}
	rows, err := s.SchemaHistory(ctx, "one", "run")
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	for _, model := range []rowmodel.Schema{rows[0].Source, rows[0].Before, rows[0].Landed} {
		if len(model.Fields) != 1 || model.Fields[0].Native != "" || model.Fields[0].Length != 42 {
			t.Fatal(model)
		}
	}
	if m.Fields[0].Native != "varchar(42)" {
		t.Fatal("recording history mutated the input")
	}
}

func TestSchemaHistoryReplay(t *testing.T) {
	s := NewMemory()
	defer s.Close()
	ctx := t.Context()
	if err := s.SaveRun(ctx, filament.RunState{Tenant: "one", Run: "r"}); err != nil {
		t.Fatal(err)
	}
	for _, seq := range []uint64{9, 4, 9} {
		if err := s.RecordSchema(ctx, "one", "r", seq, filament.SchemaRevision{Resource: "orders", Outcome: "prepared"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordSchema(ctx, "other", "r", 6, filament.SchemaRevision{}); err != nil {
		t.Fatal(err)
	}
	for tenant, want := range map[filament.TenantID]int{"one": 2, "other": 0} {
		got, err := s.SchemaHistory(ctx, tenant, "r")
		if err != nil || len(got) != want {
			t.Fatalf("tenant %s history %+v err %v", tenant, got, err)
		}
	}
}

func TestHistoryTiedCreationTimes(t *testing.T) {
	s := NewMemory()
	defer s.Close()
	ctx := t.Context()
	for _, id := range []filament.RunID{"z", "a", "m"} {
		req := filament.RunRequest{PipelineID: "p", CheckpointRoute: "r", SourceConnectionID: "src", SinkConnectionID: "dst"}
		if err := s.SaveRun(ctx, filament.RunState{Tenant: "one", Run: id, Request: req}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordSchema(ctx, "one", id, 1, filament.SchemaRevision{Resource: "table-" + string(id)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE runs SET created_at=(SELECT min(created_at) FROM runs)"); err != nil {
		t.Fatal(err)
	}
	rows, err := s.q.PreviousSchemaHistory(ctx, sqlcgen.PreviousSchemaHistoryParams{TenantID: "one", RunID: "m"})
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0], "table-a") {
		t.Fatal(rows, err)
	}
}
