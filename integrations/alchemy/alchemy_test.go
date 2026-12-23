package alchemy

import (
	"testing"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament"
)

func TestParameterFields(t *testing.T) {
	raw, err := EncodeSchema(arrow.NewSchema([]arrow.Field{
		{Name: "search", Type: arrow.BinaryTypes.String},
		{Name: "limit", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
		{Name: "fresh", Type: arrow.FixedWidthTypes.Boolean, Nullable: true},
		{Name: "page", Type: arrow.PrimitiveTypes.Int32, Nullable: true},
		{Name: "tags", Type: arrow.ListOf(arrow.BinaryTypes.String), Nullable: true},
	}, nil))
	if err != nil {
		t.Fatal(err)
	}
	got := ParameterFields(raw)
	if len(got) != 4 {
		t.Fatalf("fields = %+v, want the four scalar inputs", got)
	}
	if got[0].Name != "search" || got[0].Type != filament.FieldString || !got[0].Required {
		t.Fatalf("search = %+v", got[0])
	}
	if got[1].Type != filament.FieldString || got[1].Required || got[2].Type != filament.FieldBool {
		t.Fatalf("limit = %+v, fresh = %+v", got[1], got[2])
	}
	if got[3].Type != filament.FieldInt {
		t.Fatalf("page = %+v, want a number input for a 32-bit integer", got[3])
	}
	if ParameterFields([]byte("junk")) != nil {
		t.Fatal("a broken schema should yield no fields")
	}
}

func TestScalarInput(t *testing.T) {
	scalar, err := EncodeSchema(arrow.NewSchema([]arrow.Field{
		{Name: "search", Type: arrow.BinaryTypes.String},
		{Name: "limit", Type: arrow.PrimitiveTypes.Int64, Nullable: true},
	}, nil))
	if err != nil {
		t.Fatal(err)
	}
	nested, err := EncodeSchema(arrow.NewSchema([]arrow.Field{
		{Name: "search", Type: arrow.BinaryTypes.String},
		{Name: "tags", Type: arrow.ListOf(arrow.BinaryTypes.String), Nullable: true},
	}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !ScalarInput(scalar) || ScalarInput(nested) || ScalarInput([]byte("junk")) {
		t.Fatalf("scalar = %v, nested = %v, junk = %v", ScalarInput(scalar), ScalarInput(nested), ScalarInput([]byte("junk")))
	}
}

func TestKeyColumns(t *testing.T) {
	raw, err := EncodeSchema(arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "title", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "region", Type: arrow.BinaryTypes.String},
	}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := KeyColumns(raw); len(got) != 2 || got[0] != "id" || got[1] != "region" {
		t.Fatalf("keys = %v, want the non-nullable id and region in order", got)
	}
	if KeyColumns([]byte("junk")) != nil {
		t.Fatal("a broken schema should yield no keys")
	}
}
