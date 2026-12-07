package postgres

import (
	"encoding/binary"
	"testing"

	"github.com/jackc/pglogrepl"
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
