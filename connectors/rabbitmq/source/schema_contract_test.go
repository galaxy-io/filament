package source

import (
	"context"
	"testing"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestSchemaContractBase(t *testing.T) {
	schema := messageBaseSchema("orders")

	if schema.Resource != "orders" {
		t.Fatalf("unexpected resource: %s", schema.Resource)
	}

	if len(schema.Fields) != 2 {
		t.Fatalf("unexpected field count: %d", len(schema.Fields))
	}

	if schema.Fields[0].Name != "stream" ||
		schema.Fields[0].Logical != rowmodel.LogicalString {
		t.Fatal("invalid stream field")
	}

	if schema.Fields[1].Name != "offset" ||
		schema.Fields[1].Logical != rowmodel.LogicalInt64 {
		t.Fatal("invalid offset field")
	}
}

func TestSchemaContractMetadata(t *testing.T) {
	schema, err := New().Schema(context.Background(), "orders")
	if err != nil {
		t.Fatal(err)
	}

	if schema.Resource != "orders" {
		t.Fatal("resource identity was not preserved")
	}

	fields := make(map[string]bool)

	for _, field := range schema.Fields {
		if fields[field.Name] {
			t.Fatalf("duplicate field: %s", field.Name)
		}

		fields[field.Name] = true
	}

	for _, name := range []string{
		"stream",
		"offset",
		"_filament_event_id",
	} {
		if !fields[name] {
			t.Fatalf("missing field: %s", name)
		}
	}
}

func TestSchemaContractIndependentResources(t *testing.T) {
	src := New()

	a, err := src.Schema(context.Background(), "orders")
	if err != nil {
		t.Fatal(err)
	}

	b, err := src.Schema(context.Background(), "customers")
	if err != nil {
		t.Fatal(err)
	}

	if a.Resource != "orders" || b.Resource != "customers" {
		t.Fatal("resource identities were not preserved")
	}
}

func TestBindingContractMatchingMembership(t *testing.T) {
	admitted := filament.ReplicationStream{
		ConsumerConfig: map[string]any{
			"streams": []string{"orders", "customers"},
		},
	}

	cfg := map[string]any{
		"streams": []string{"customers", "orders"},
	}

	bound, err := New().BindReplicationStream(cfg, admitted)
	if err != nil {
		t.Fatal(err)
	}

	if bound == nil {
		t.Fatal("nil bound configuration")
	}
}

func TestBindingContractRejectDifferentMembership(t *testing.T) {
	admitted := filament.ReplicationStream{
		ConsumerConfig: map[string]any{
			"streams": []string{"orders"},
		},
	}

	cfg := map[string]any{
		"streams": []string{"customers"},
	}

	if _, err := New().BindReplicationStream(cfg, admitted); err == nil {
		t.Fatal("different membership accepted")
	}
}

func TestBindingContractRejectEmptyMembership(t *testing.T) {
	admitted := filament.ReplicationStream{
		ConsumerConfig: map[string]any{},
	}

	cfg := map[string]any{
		"streams": []string{"orders"},
	}

	if _, err := New().BindReplicationStream(cfg, admitted); err == nil {
		t.Fatal("empty admitted membership accepted")
	}
}

func TestBindingContractIndependentConfiguration(t *testing.T) {
	admitted := filament.ReplicationStream{
		ConsumerConfig: map[string]any{
			"streams": []string{"orders"},
		},
	}

	cfg := map[string]any{
		"streams": []string{"orders"},
		"marker":  "original",
	}

	bound, err := New().BindReplicationStream(cfg, admitted)
	if err != nil {
		t.Fatal(err)
	}

	bound["marker"] = "changed"

	if cfg["marker"] != "original" {
		t.Fatal("caller configuration was mutated")
	}
}
