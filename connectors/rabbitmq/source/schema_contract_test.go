package source

import (
	"context"
	"reflect"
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

	fields := make(map[string]rowmodel.Field)

	for _, field := range schema.Fields {
		if _, exists := fields[field.Name]; exists {
			t.Fatalf("duplicate field: %s", field.Name)
		}
		fields[field.Name] = field
	}

	for _, name := range []string{"stream", "offset"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("missing field: %s", name)
		}
	}

	expected := []rowmodel.Field{
		{Name: rowmodel.EventIDField, Logical: rowmodel.LogicalString, Nullable: true},
		{Name: rowmodel.EventIdentityField, Logical: rowmodel.LogicalBytes, Nullable: true},
		{Name: rowmodel.EventTimestampField, Logical: rowmodel.LogicalString, Nullable: true},
		{Name: rowmodel.EventHeadersField, Logical: rowmodel.LogicalBytes, Nullable: true},
		{Name: rowmodel.EventKeyField, Logical: rowmodel.LogicalBytes, Nullable: true},
	}

	for _, want := range expected {
		got, ok := fields[want.Name]
		if !ok {
			t.Fatalf("missing metadata field: %s", want.Name)
		}

		if got.Logical != want.Logical || got.Nullable != want.Nullable {
			t.Errorf("metadata field %s: got %+v, want %+v", want.Name, got, want)
		}
	}

	if _, ok := fields[rowmodel.EventPayloadField]; ok {
		t.Fatal("unexpected raw event payload field")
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
		"marker":  "preserved",
	}

	bound, err := New().BindReplicationStream(cfg, admitted)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(bound, cfg) {
		t.Fatalf("bound configuration: got %#v, want %#v", bound, cfg)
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

	if !reflect.DeepEqual(bound, cfg) {
		t.Fatalf("bound configuration: got %#v, want %#v", bound, cfg)
	}

	bound["marker"] = "changed"

	if cfg["marker"] != "original" {
		t.Fatal("caller configuration was mutated")
	}
}
