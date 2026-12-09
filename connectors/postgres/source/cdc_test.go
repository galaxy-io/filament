package postgres

import (
	"encoding/binary"
	"strings"
	"testing"

	"github.com/jackc/pglogrepl"

	"github.com/galaxy-io/filament/rowmodel"
)

func TestPostgresCDCBootstrapFloorIncludesBoundaryRecord(t *testing.T) {
	const resource = "customers"
	floor := pglogrepl.LSN(100)
	run := pgCDCRun{floors: map[string]pglogrepl.LSN{resource: floor}}

	if run.pastFloor(resource, floor-1) {
		t.Fatal("record before bootstrap floor must be filtered")
	}
	if !run.pastFloor(resource, floor) {
		t.Fatal("record at bootstrap floor must be replayed")
	}
	if !run.pastFloor(resource, floor+1) {
		t.Fatal("record after bootstrap floor must be replayed")
	}
	if !run.pastFloor("orders", floor-1) {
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
	run := pgCDCRun{floors: map[string]pglogrepl.LSN{resource: 100}}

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
		schema: "public", relations: map[uint32]*cdcRelation{}, floors: map[string]pglogrepl.LSN{}, anchors: map[string]pgSnapshot{},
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
