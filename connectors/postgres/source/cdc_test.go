package postgres

import (
	"testing"

	"github.com/jackc/pglogrepl"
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
