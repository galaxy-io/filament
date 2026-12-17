package redshift

import (
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestTextStorageLimits(t *testing.T) {
	model := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{
		{Name: "n", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "fixed", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "varying", Logical: rowmodel.LogicalString, Nullable: true},
	}}
	var live conform.Destination
	addColumn(&live, dbprofile.Column{Name: "fixed", Type: "character", Bytes: 4, Nullable: true})
	addColumn(&live, dbprofile.Column{Name: "varying", Type: "character varying", Bytes: 4, Nullable: true})
	plan, err := conform.Compile(model, conform.Profile{}, typeProfile, conform.WithColumns(live))
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(model))
	defer b.Release()
	full := strings.Repeat("1", maxVarcharBytes)
	b.Field(0).(*array.StringBuilder).AppendValues([]string{"123", full, full + "1"}, nil)
	for _, i := range []int{1, 2} {
		b.Field(i).(*array.StringBuilder).AppendValues([]string{"abcd", "é", "abcde"}, nil)
	}
	rec := b.NewRecordBatch()
	defer rec.Release()
	out, counts, err := plan.Apply(nil, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if out.Column(0).ValueStr(0) != "123" || out.Column(0).ValueStr(1) != full || !out.Column(0).IsNull(2) || len(counts) != 4 || counts[0].Rule != conform.RuleTextLength || counts[0].Action != conform.ActionNull {
		t.Fatal(counts)
	}
	if !out.Column(1).IsNull(1) || out.Column(2).ValueStr(1) != "é" || out.Column(1).ValueStr(2) != "abcd" || out.Column(2).ValueStr(2) != "abcd" {
		t.Fatal(counts)
	}
}

func TestTimeIncludesMidnight(t *testing.T) {
	bound := typeProfile.Types[rowmodel.LogicalTime][0].(conform.Time)
	if bound.Min != 0 || bound.Max != 24*time.Hour {
		t.Fatal(bound)
	}
}

// The profile describes what the sink's columns hold. It must not move any
// column the sink already creates, or existing tables would drift.
func TestTypeProfileKeepsEveryColumnType(t *testing.T) {
	conformtest.Declares(t, typeProfile)
	conformtest.KeepsColumnTypes(t, typeProfile, func(f rowmodel.Field) string {
		target, stage := columnTypes(f)
		return target + "/" + stage
	})
}
