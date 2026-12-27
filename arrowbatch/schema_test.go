package arrowbatch

import (
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"

	"github.com/galaxy-io/filament/rowmodel"
)

// everyLogical lists each logical type with any variant that changes its storage.
var everyLogical = []rowmodel.Field{
	{Logical: rowmodel.LogicalBool},
	{Logical: rowmodel.LogicalInt16},
	{Logical: rowmodel.LogicalInt32},
	{Logical: rowmodel.LogicalInt64},
	{Logical: rowmodel.LogicalFloat32},
	{Logical: rowmodel.LogicalFloat64},
	{Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2},
	{Logical: rowmodel.LogicalDecimal, Precision: 65, Scale: 30},
	{Logical: rowmodel.LogicalDecimal, Precision: 4, Scale: -2, DecimalAsText: true},
	{Logical: rowmodel.LogicalDecimal, Precision: 4, Scale: 6, DecimalAsText: true},
	{Logical: rowmodel.LogicalDecimal},
	{Logical: rowmodel.LogicalString},
	{Logical: rowmodel.LogicalString, Length: 50},
	{Logical: rowmodel.LogicalBytes},
	{Logical: rowmodel.LogicalBytes, Length: 16},
	{Logical: rowmodel.LogicalDate},
	{Logical: rowmodel.LogicalTime},
	{Logical: rowmodel.LogicalTime, Resolution: 1000},
	{Logical: rowmodel.LogicalTimestamp},
	{Logical: rowmodel.LogicalTimestamp, Resolution: 1000000},
	{Logical: rowmodel.LogicalTimestampTZ},
	{Logical: rowmodel.LogicalJSON},
	{Logical: rowmodel.LogicalUUID},
	{Logical: rowmodel.LogicalArray},
}

func TestEveryLogicalCoversRowmodel(t *testing.T) {
	for _, logical := range rowmodel.LogicalTypes {
		if !slices.ContainsFunc(everyLogical, func(f rowmodel.Field) bool { return f.Logical == logical }) {
			t.Errorf("logical type %q has no round-trip case; add it here and to FieldOf", logical)
		}
	}
}

func TestDecimalTextStorageIsExplicit(t *testing.T) {
	f := rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 4, Scale: -2}
	if Type(f).ID() != arrow.DECIMAL128 {
		t.Fatal("expected decimal128 by default")
	}
	f.DecimalAsText = true
	if Type(f).ID() != arrow.STRING {
		t.Fatal("expected text storage for explicitly flagged decimal")
	}
}

func TestFieldOfRejectsInvalidBounds(t *testing.T) {
	for key, value := range map[string]string{
		metaLength: "-1", metaResolution: "-1", metaPrecision: "-1",
		metaScale: "invalid", metaDecimalAsText: "invalid",
	} {
		f := Field(rowmodel.Field{Logical: rowmodel.LogicalDecimal})
		f.Metadata = arrow.NewMetadata([]string{MetaLogical, key}, []string{string(rowmodel.LogicalDecimal), value})
		if _, err := FieldOf(f); err == nil {
			t.Errorf("accepted %s=%q", key, value)
		}
	}
}

func TestFieldOfInvertsField(t *testing.T) {
	for _, want := range everyLogical {
		want.Name, want.Nullable, want.Native = "c", true, "native_"+string(want.Logical)
		got, err := FieldOf(Field(want))
		if err != nil {
			t.Fatalf("%s: %v", want.Logical, err)
		}
		if got != want {
			t.Errorf("FieldOf(Field(%+v)) = %+v", want, got)
		}
	}
}
