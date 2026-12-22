package pipeline

import (
	"testing"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/rowmodel"
	schemadrift "github.com/galaxy-io/filament/schema"
)

func TestPendingDoesNotConsumeFailureLimit(t *testing.T) {
	p := New(Config{Failures: FailurePolicy{Isolate: true, MaxFailedResources: 1}})
	for _, name := range []string{"a", "b"} {
		if err := p.FailPreparation(name, &schemadrift.PendingError{BlockError: &schemadrift.BlockError{Resource: name}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.FailPreparation("bad", &schemadrift.BlockError{Resource: "bad"}); err != nil {
		t.Fatal(err)
	}
	if err := p.FailPreparation("worse", &schemadrift.BlockError{Resource: "worse"}); err == nil {
		t.Fatal("expected failure limit")
	}
}

func TestCustomSizes(t *testing.T) {
	actual := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "name", Logical: rowmodel.LogicalString, Length: 10}, {Name: "cost", Logical: rowmodel.LogicalDecimal, Precision: 8, Scale: 2}}}
	input := actual.Clone()
	input.Fields[0].Length = 100
	input.Fields[1].Precision = 20
	input.Fields[1].Scale = 5
	sizes := map[string]string{"name": "varchar(30)", "cost": "decimal(11,4)"}
	c := Conformance{SafeWiden: true, Reviews: map[string]schemadrift.Review{"t": {ColumnTypes: sizes}}, Destinations: map[string]conform.Destination{"t": {Schema: actual}}, To: conform.Profile{Types: map[rowmodel.LogicalType][]conform.Constraint{rowmodel.LogicalString: {conform.Text{}}, rowmodel.LogicalDecimal: {conform.Decimal{MaxPrecision: 65, MaxScale: 30}}}}}
	got, err := c.Landed(input)
	if err != nil {
		t.Fatal(err)
	}
	if got.Fields[0].Length != 30 || got.Fields[1].Precision != 11 || got.Fields[1].Scale != 4 || input.Fields[1].Scale != 5 || actual.Fields[0].Length != 10 {
		t.Fatalf("landed %+v", got)
	}
	for _, decl := range []string{"decimal(10,5)", "decimal(10,1)", "decimal(12,3) DROP", "decimal(1001,2)", "varchar(8)"} {
		sizes["cost"] = decl
		if _, err := c.Landed(input); err == nil {
			t.Errorf("accepted %s", decl)
		}
	}
	sizes["cost"] = "decimal(11,4)"
	input.PrimaryKey = []string{"name"}
	if _, err := c.Landed(input); err == nil {
		t.Fatal("key edit allowed")
	}
}
