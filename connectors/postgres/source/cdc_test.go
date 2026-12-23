package postgres

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pglogrepl"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestPostgresCDCBootstrapFloorIncludesBoundaryRecord(t *testing.T) {
	const resource = "customers"
	floor := pglogrepl.LSN(100)
	run := pgCDCRun{floors: map[string]cdcPosition{resource: {commit: floor}}}

	if run.pastFloor(resource, cdcPosition{commit: floor - 1, change: floor - 2}) {
		t.Fatal("record of a transaction committed before bootstrap floor must be filtered")
	}
	if !run.pastFloor(resource, cdcPosition{commit: floor, change: floor - 1}) {
		t.Fatal("record of a transaction committed at bootstrap floor must be replayed")
	}
	if !run.pastFloor(resource, cdcPosition{commit: floor + 1, change: floor - 1}) {
		t.Fatal("record written before bootstrap floor by a transaction committed after it must be replayed")
	}
	if !run.pastFloor("orders", cdcPosition{commit: floor - 1, change: floor - 2}) {
		t.Fatal("resource without a floor must not be filtered")
	}
}

// pgoutputBegin encodes a BEGIN message: final LSN, commit time, xid.
func pgoutputBegin(final pglogrepl.LSN, xid uint32) []byte {
	b := make([]byte, 21)
	b[0] = 'B'
	binary.BigEndian.PutUint64(b[1:], uint64(final))
	binary.BigEndian.PutUint32(b[17:], xid)
	return b
}

func TestPostgresCDCFloorComparesTransactionCommit(t *testing.T) {
	const resource = "customers"
	run := pgCDCRun{floors: map[string]cdcPosition{resource: {commit: 100}}}

	// Wrote at 90, commits at 150: outside the floor's commit prefix.
	if _, err := run.process(pgoutputBegin(150, 7), 80); err != nil {
		t.Fatal(err)
	}
	if !run.pastFloor(resource, run.floorPosition(90)) {
		t.Fatal("row of a transaction committing after the floor must be replayed")
	}

	// Committed at 95, before the floor: already in the snapshot or checkpoint.
	if _, err := run.process(pgoutputBegin(95, 8), 60); err != nil {
		t.Fatal(err)
	}
	if run.pastFloor(resource, run.floorPosition(70)) {
		t.Fatal("row of a transaction committed before the floor must be filtered")
	}
}

// A change logged before a key column was renamed stops a continuous stream
// once it applies. Skipping it would acknowledge it.
func TestMissingKeyColumnStopsTheStream(t *testing.T) {
	const table = "t"
	run := pgCDCRun{
		schema: "public", relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{}, anchors: map[string]pgSnapshot{},
		tracked: map[string]*cdcTable{table: {pks: []string{"tenant", "uid"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{
			{Name: "tenant", Logical: rowmodel.LogicalInt64, Native: "int8"}, {Name: "uid", Logical: rowmodel.LogicalInt64, Native: "int8"},
		}}}},
	}
	// The old key was id alone, so an old tuple carries no tenant.
	run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: table, Columns: []*pglogrepl.RelationMessageColumn{
		{Name: "tenant", DataType: 20}, {Name: "id", DataType: 20},
	}})
	const (
		row = "N\x00\x02t\x00\x00\x00\x011t\x00\x00\x00\x012"
		old = "K\x00\x02nt\x00\x00\x00\x011"
		rel = "\x00\x00\x00\x01"
	)
	changes := map[string]string{"insert": "I" + rel + row, "update": "U" + rel + row, "key update": "U" + rel + old + row, "delete": "D" + rel + old}
	for name, change := range changes {
		if _, err := run.process([]byte(change), 0x10); err == nil || !strings.Contains(err.Error(), "lacks column uid") {
			t.Errorf("%s = %v, want the missing key column", name, err)
		}
	}
	// A baseline that has yet to start reads what these changes did.
	run.unanchor(table)
	run.retains = map[string]bool{table: true}
	for name, change := range changes {
		if _, err := run.process([]byte(change), 0x10); err != nil {
			t.Errorf("%s before the baseline = %v", name, err)
		}
	}
}

// rowInlet keeps each row a decoder writes, as its operation and values.
type rowInlet struct{ rows []string }

func (in *rowInlet) Builder(_ string, _ int, schema rowmodel.Schema) (arrowbatch.RowWriter, error) {
	return arrowbatch.NewBuilder(arrowbatch.Schema(schema), nil, arrowbatch.Options{MaxRows: 1}, in), nil
}

func (in *rowInlet) Chunk(b *arrowbatch.Batch) error {
	defer b.Release()
	op := rowmodel.OpInsert // a batch of inserts carries no operations
	if b.Operations().Len() > 0 {
		op = b.Operations().At(0)
	}
	row := []string{map[rowmodel.Operation]string{rowmodel.OpInsert: "insert", rowmodel.OpUpdate: "update", rowmodel.OpDelete: "delete"}[op]}
	for _, column := range b.Rows().Columns() {
		row = append(row, column.ValueStr(0))
	}
	in.rows = append(in.rows, strings.Join(row, " "))
	return nil
}

func (*rowInlet) Drained(rowmodel.Meta, int) error { return nil }

// pgoutputTuple encodes a tuple of the given kind. "-" is a null and "~" an
// unchanged TOAST value.
func pgoutputTuple(kind string, values ...string) string {
	b := []byte(kind)
	b = binary.BigEndian.AppendUint16(b, uint16(len(values))) //nolint:gosec // a few columns
	for _, v := range values {
		switch v {
		case "-":
			b = append(b, 'n')
		case "~":
			b = append(b, 'u')
		default:
			b = append(b, 't')
			b = binary.BigEndian.AppendUint32(b, uint32(len(v))) //nolint:gosec // a few bytes
			b = append(b, v...)
		}
	}
	return string(b)
}

// An update's unchanged TOAST value comes from the old row when that holds it.
// Otherwise the run stops and writes nothing in its place.
func TestUnchangedTOASTValueComesFromTheOldRow(t *testing.T) {
	const missing = "missing"
	row := func(values ...string) string { return pgoutputTuple("N", values...) }
	for _, tc := range []struct {
		name string
		// fields the resource reads, "id body note" when empty.
		fields    []string
		untracked bool
		// unanchored puts the change below the floor of a table read again.
		unanchored, retains bool
		change              string
		want                []string
	}{
		{name: "no old row", change: row("1", "~", "b"), want: []string{missing}},
		{name: "old row", change: pgoutputTuple("O", "1", "big", "a") + row("1", "~", "b"), want: []string{"update 1 big b"}},
		{name: "moved with the old row", change: pgoutputTuple("O", "1", "big", "a") + row("2", "~", "a"), want: []string{"delete 1 (null) (null)", "insert 2 big a"}},
		{name: "moved with the old key", change: pgoutputTuple("K", "1", "-", "-") + row("2", "~", "a"), want: []string{missing}},
		{name: "old key and the same key", change: pgoutputTuple("K", "1", "-", "-") + row("1", "~", "b"), want: []string{missing}},
		{name: "identity index holds the value", change: pgoutputTuple("K", "1", "big", "-") + row("1", "~", "b"), want: []string{"update 1 big b"}},
		{name: "null is a value when it is logged", change: pgoutputTuple("O", "1", "big", "a") + row("1", "-", "b"), want: []string{"update 1 (null) b"}},
		{name: "unchanged key", change: pgoutputTuple("K", "1", "-", "-") + row("~", "x", "b"), want: []string{"update 1 x b"}},
		{name: "column not selected", fields: []string{"id", "note"}, change: row("1", "~", "b"), want: []string{"update 1 b"}},
		{name: "table not selected", untracked: true, change: row("1", "~", "b")},
		{name: "moved before the table is read again", unanchored: true, change: pgoutputTuple("K", "1", "-", "-") + row("2", "~", "a")},
		{name: "moved before a kept table is read again", unanchored: true, retains: true, change: pgoutputTuple("K", "1", "-", "-") + row("2", "~", "a"), want: []string{"delete 1 (null) (null)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const table = "t"
			if tc.fields == nil {
				tc.fields = []string{"id", "body", "note"}
			}
			schema := rowmodel.Schema{Resource: table, PrimaryKey: []string{"id"}}
			for _, name := range tc.fields {
				schema.Fields = append(schema.Fields, rowmodel.Field{Name: name, Logical: rowmodel.LogicalString, Native: "text", Nullable: true})
			}
			in := &rowInlet{}
			run := pgCDCRun{sink: in, schema: "public", relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{}, tracked: map[string]*cdcTable{}}
			if !tc.untracked {
				run.tracked[table] = &cdcTable{pks: schema.PrimaryKey, schema: schema}
			}
			if tc.unanchored {
				run.floors[table] = cdcPosition{commit: unanchoredFloor}
				run.retains = map[string]bool{table: tc.retains}
			}
			run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: table, Columns: []*pglogrepl.RelationMessageColumn{
				{Name: "id", DataType: 25, Flags: 1}, {Name: "body", DataType: 25}, {Name: "note", DataType: 25},
			}})
			_, err := run.process([]byte("U\x00\x00\x00\x01"+tc.change), 0x10)
			got := in.rows
			if err != nil {
				for _, want := range []string{`"body"`, "public.t", "0/10", "REPLICA IDENTITY FULL"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %v, want it to name %s", err, want)
					}
				}
				got = append(got, missing)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("rows = %q, want %q (error %v)", got, tc.want, err)
			}
		})
	}
}

func TestPostgresCDCRowCursorResumesInsideItsTransaction(t *testing.T) {
	const resource = "customers"
	cursor := cdcPosition{commit: 200, change: 150}
	parsed, err := parseCDCPosition(cursor.String())
	if err != nil || parsed != cursor {
		t.Fatalf("parse(%q) = %v, %v; want %v", cursor.String(), parsed, err, cursor)
	}
	run := pgCDCRun{floors: map[string]cdcPosition{resource: parsed}}

	if run.pastFloor(resource, cdcPosition{commit: 200, change: 149}) {
		t.Fatal("earlier record of the cursor's transaction must be filtered")
	}
	if !run.pastFloor(resource, cdcPosition{commit: 200, change: 150}) {
		t.Fatal("record at the cursor must be replayed")
	}
	if !run.pastFloor(resource, cdcPosition{commit: 300, change: 100}) {
		t.Fatal("record of a later transaction must be replayed even below the cursor's change")
	}
	if run.pastFloor(resource, cdcPosition{commit: 199, change: 180}) {
		t.Fatal("record of an earlier transaction must be filtered")
	}
}

func TestTruncateAfterRowCursorInItsTransactionStopsTheRun(t *testing.T) {
	const table = "t"
	run := pgCDCRun{
		schema: "public", relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{table: {commit: 200, change: 150}},
		tracked: map[string]*cdcTable{table: {pks: []string{"id"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{
			{Name: "id", Logical: rowmodel.LogicalInt64, Native: "int8"},
		}}}},
	}
	run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: table, Columns: []*pglogrepl.RelationMessageColumn{
		{Name: "id", DataType: 20, Flags: 1},
	}})
	if _, err := run.process(pgoutputBegin(200, 7), 100); err != nil {
		t.Fatal(err)
	}
	truncate := "T\x00\x00\x00\x01\x00\x00\x00\x00\x01"
	if _, err := run.process([]byte(truncate), 140); err != nil {
		t.Fatalf("truncate before the cursor = %v, want it skipped", err)
	}
	if _, err := run.process([]byte(truncate), 160); err == nil || !strings.Contains(err.Error(), "TRUNCATE") {
		t.Fatalf("truncate after the cursor = %v, want the truncate error", err)
	}
}

type toastWriter struct {
	stubTimeWriter
	value string
	meta  []rowmodel.Meta
}

func (w *toastWriter) StringBytes(b []byte)         { w.value = string(b) }
func (w *toastWriter) String(v string)              { w.value = v }
func (w *toastWriter) EndRow(m rowmodel.Meta) error { w.meta = append(w.meta, m); return nil }

func TestCDCUnchangedToast(t *testing.T) {
	const (
		update = "U\x00\x00\x00\x01"
		key    = "\x00\x02t\x00\x00\x00\x011"
		next   = "\x00\x02t\x00\x00\x00\x012"
	)
	for _, tc := range []struct {
		name, change         string
		allow, missing, fail bool
		value                string
	}{
		{"full old", "O" + key + "t\x00\x00\x00\x03oldN" + key + "u", false, false, false, "old"},
		{"key only", "K" + key + "nN" + key + "u", true, true, false, ""},
		{"absent", "N" + key + "u", true, true, false, ""},
		{"sql null", "N" + key + "n", true, false, false, ""},
		{"unsupported", "N" + key + "u", false, false, true, ""},
		{"key move", "K" + key + "nN" + next + "u", true, false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &toastWriter{}
			run := pgCDCRun{schema: "public", inTxn: true, commitLSN: 123, relations: map[uint32]*cdcRelation{}, partialUpdates: map[string]bool{"jobs": tc.allow}, tracked: map[string]*cdcTable{"jobs": {writer: w, anchorID: "anchor", pks: []string{"id"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64, Native: "int8"}, {Name: "payload", Logical: rowmodel.LogicalString, Native: "text"}}}}}}
			run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: "jobs", Columns: []*pglogrepl.RelationMessageColumn{{Name: "id", DataType: 20, Flags: 1}, {Name: "payload", DataType: 25}}})
			_, err := run.process([]byte(update+tc.change), 100)
			if tc.fail {
				if err == nil || !strings.Contains(err.Error(), "unchanged TOAST") || len(w.meta) != 0 {
					t.Fatalf("err=%v rows=%v", err, w.meta)
				}
				return
			}
			if err != nil || len(w.meta) != 1 || w.value != tc.value || (len(w.meta[0].Unchanged) > 0) != tc.missing {
				t.Fatalf("err=%v rows=%v value=%q", err, w.meta, w.value)
			}
			if tc.missing && w.meta[0].Unchanged[0] != 1 {
				t.Fatal("wrong field")
			}
		})
	}
}
