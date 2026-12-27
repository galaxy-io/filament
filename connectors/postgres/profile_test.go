package postgres

import (
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/conform/conformtest"
	sink "github.com/galaxy-io/filament/connectors/postgres/sink"
	source "github.com/galaxy-io/filament/connectors/postgres/source"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestJulianDayZero(t *testing.T) {
	for _, profile := range []conform.Profile{source.New().Spec().Types, sink.New().Spec().Types} {
		for _, logical := range []rowmodel.LogicalType{rowmodel.LogicalDate, rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ} {
			for _, bound := range profile.Types[logical] {
				if calendar, ok := bound.(conform.Temporal); ok && !calendar.Min.Equal(time.Date(-4713, 11, 24, 0, 0, 0, 0, time.UTC)) {
					t.Fatal(logical, calendar.Min)
				}
			}
		}
	}
}

// Postgres holds what Postgres emits, so a copy between two databases keeps
// every column as declared. SQL_ASCII can emit invalid UTF-8 and json
// accepts numbers and Unicode escapes that jsonb refuses.
func TestPostgresToPostgresChecksOnlyWhatTheSinkCanRefuse(t *testing.T) {
	from, to := source.New().Spec().Types, sink.New().Spec().Types
	fields := conformtest.Fields()
	schema := rowmodel.Schema{Resource: "t", Fields: fields}
	plan, err := conform.Compile(schema, from, to)
	if err != nil {
		t.Fatal(err)
	}
	for i, landed := range plan.Schema().Fields {
		if landed != fields[i] {
			t.Errorf("%s: lands as %+v", fields[i].Name, landed)
		}
	}

	// With text out of the picture nothing is left to check.
	var rest []rowmodel.Field
	for _, f := range fields {
		switch f.Logical {
		case rowmodel.LogicalString, rowmodel.LogicalArray, rowmodel.LogicalJSON:
		default:
			rest = append(rest, f)
		}
	}
	plan, err = conform.Compile(rowmodel.Schema{Resource: "t", Fields: rest}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Identity() {
		t.Error("a column Postgres emits and holds alike must plan no check")
	}

	// A source that declares nothing is checked on every bounded column.
	plan, err = conform.Compile(rowmodel.Schema{Resource: "t", Fields: rest}, conform.Profile{}, to)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Identity() {
		t.Error("an undeclared source must be checked")
	}
}

func TestPostgresJSONToJSONB(t *testing.T) {
	schema := rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "doc", Logical: rowmodel.LogicalJSON, Nullable: true}}}
	plan, err := conform.Compile(schema, source.New().Spec().Types, sink.New().Spec().Types)
	if err != nil {
		t.Fatal(err)
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowbatch.Schema(schema))
	defer b.Release()
	col := b.Field(0).(*array.StringBuilder)
	col.AppendValues([]string{"1e131071", "1e-16383", "{\"n\":1e131072}", "1e-16384", "\"\\ud800\""}, nil)
	rec := b.NewRecordBatch()
	defer rec.Release()
	out, changes, err := plan.Apply(nil, rec)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Release()
	if len(changes) != 1 || changes[0].Rule != conform.RuleJSONInvalid || changes[0].Values != 3 {
		t.Fatalf("unexpected JSON changes: %+v", changes)
	}
	for i := range out.Column(0).Len() {
		if out.Column(0).IsNull(i) != (i >= 2) {
			t.Fatalf("row %d has unexpected nullability", i)
		}
	}
}
