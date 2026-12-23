package postgres

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

// A pre-existing destination column whose live type differs from the desired
// type must not receive binary COPY. The payload carries no type information,
// so the server would feed the bytes to the live column's binary receive
// function and silently reinterpret them. Direct writes fall back to text
// COPY, where the server cast converts or errors. Temp table folds keep
// binary, because the temp table is built with the desired types.
func TestDirectCopierFallsBackToTextOnLiveTypeMismatch(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{{Name: "v", Logical: rowmodel.LogicalFloat64}}}
	schema := arrowbatch.Schema(rs)
	col := &collect{}
	b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 4}, col)
	b.Float64(1.5)
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer col.chunks[0].Release()
	rows := col.chunks[0].Rows()

	newTable := func(directText bool) *table {
		return &table{
			idents:     []string{`"v"`},
			types:      []string{"double precision"},
			directText: directText,
		}
	}

	direct, err := newTable(true).copierFor(rows, true)
	if err != nil {
		t.Fatal(err)
	}
	if direct.binary {
		t.Fatal("direct COPY into a live type mismatch must not be binary")
	}
	if sql := direct.sql(`"s"."t"`, []string{`"v"`}); strings.Contains(sql, "BINARY") {
		t.Fatalf("direct COPY sql = %q, want text format", sql)
	}
	payload, _ := direct.encode(rows, 0, 1, false, nil)
	if string(payload) != "1.5\n" {
		t.Fatalf("direct payload = %q, want text form of 1.5", payload)
	}

	temp, err := newTable(true).copierFor(rows, false)
	if err != nil {
		t.Fatal(err)
	}
	if !temp.binary {
		t.Fatal("temp table COPY keeps binary, the temp table carries the desired types")
	}

	// The same table must not serve the binary temp renderer to a direct
	// write of the same schema, or the other way round.
	shared := newTable(true)
	if _, err := shared.copierFor(rows, false); err != nil {
		t.Fatal(err)
	}
	sharedDirect, err := shared.copierFor(rows, true)
	if err != nil {
		t.Fatal(err)
	}
	if sharedDirect.binary {
		t.Fatal("direct COPY reused the binary temp renderer")
	}

	matched, err := newTable(false).copierFor(rows, true)
	if err != nil {
		t.Fatal(err)
	}
	if !matched.binary {
		t.Fatal("direct COPY with matching live types keeps binary")
	}
}

func TestLiveTypesDiffer(t *testing.T) {
	tests := []struct {
		name    string
		desired []string
		live    map[string]string
		want    bool
	}{
		{"exact match", []string{"double precision"}, map[string]string{"v": "double precision"}, false},
		{"float into bigint", []string{"double precision"}, map[string]string{"v": "bigint"}, true},
		{"bigint into float", []string{"bigint"}, map[string]string{"v": "double precision"}, true},
		{"timestamp into timestamptz", []string{"timestamp"}, map[string]string{"v": "timestamp with time zone"}, true},
		{"native alias", []string{"int8"}, map[string]string{"v": "bigint"}, false},
		{"varchar alias", []string{"varchar"}, map[string]string{"v": "character varying"}, false},
		{"bounded varchar as format_type renders it", []string{"varchar(20)"}, map[string]string{"v": "character varying(20)"}, false},
		{"bounded varchar length differs", []string{"varchar(20)"}, map[string]string{"v": "character varying(10)"}, true},
		{"bounded char as format_type renders it", []string{"char(3)"}, map[string]string{"v": "character(3)"}, false},
		{"numeric precision", []string{"numeric(10,2)"}, map[string]string{"v": "numeric(10,2)"}, false},
		{"numeric precision differs", []string{"numeric(10,2)"}, map[string]string{"v": "numeric"}, true},
		{"jsonb into text", []string{"jsonb"}, map[string]string{"v": "text"}, true},
		{"missing live column", []string{"bigint"}, map[string]string{}, true},
		{"second column differs", []string{"bigint", "text"}, map[string]string{"v": "bigint", "w": "bytea"}, true},
	}
	names := []string{"v", "w"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := liveTypesDiffer(names[:len(tt.desired)], tt.desired, tt.live); got != tt.want {
				t.Fatalf("liveTypesDiffer() = %v, want %v", got, tt.want)
			}
		})
	}
}
