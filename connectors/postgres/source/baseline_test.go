package postgres

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/jackc/pglogrepl"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

func cursorPosition(t *testing.T, c baselineCursor) filament.Position {
	t.Helper()
	p, err := c.position()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The Postgres anchor and progress ride in the generic cursor and come back
// intact, and the shared codec orders them by epoch.
func TestBaselineCursorRoundTrip(t *testing.T) {
	relations := []baselineRelation{{Name: `"public"."a"`, Filenode: 1}, {Name: `"public"."b"`, Filenode: 2}}
	owed := baselineCursor{Generation: 1, Seq: 1, pgAnchor: pgAnchor{LSN: "0/10", Snapshot: "700:705:702", Pages: 64, Relations: relations}, pgProgress: pgProgress{Rel: 1, Next: 64, Owed: &pgBlock{Block: 64}}}
	back, err := parseBaselineCursor(cursorPosition(t, owed))
	if err != nil || !reflect.DeepEqual(back, owed) {
		t.Fatalf("round trip = %+v %v, want %+v", back, err, owed)
	}
	var generic struct {
		Owed bool `json:"owed"`
	}
	if err := json.Unmarshal(cursorPosition(t, owed).Value, &generic); err != nil || !generic.Owed {
		t.Fatalf("a window owing merge must set owed: %+v %v", generic, err)
	}
	merged := owed
	merged.Seq, merged.Owed = 2, nil
	codec := streamkit.BaselineCursorCodec{Name: BaselineCodec}
	if order, err := codec.Compare(cursorPosition(t, owed), cursorPosition(t, merged)); err != nil || order != filament.PositionBefore {
		t.Fatalf("merge epoch = %v %v, want after its land epoch", order, err)
	}
}

func TestBaselineCursorValidation(t *testing.T) {
	relations := []baselineRelation{{Name: "a", Filenode: 1}}
	anchor := pgAnchor{LSN: "0/10", Snapshot: "7:7:", Pages: 64, Relations: relations}
	for name, c := range map[string]baselineCursor{
		"no window size":     {Generation: 1, pgAnchor: pgAnchor{LSN: "0/10", Snapshot: "7:7:", Relations: relations}},
		"bad anchor":         {Generation: 1, pgAnchor: pgAnchor{LSN: "nope", Snapshot: "7:7:", Pages: 4}},
		"bad snapshot":       {Generation: 1, pgAnchor: pgAnchor{LSN: "0/10", Snapshot: "7", Pages: 4}},
		"owed past next":     {Generation: 1, pgAnchor: anchor, pgProgress: pgProgress{Next: 8, Owed: &pgBlock{Block: 8}}},
		"owed past relation": {Generation: 1, pgAnchor: anchor, pgProgress: pgProgress{Next: 8, Owed: &pgBlock{Rel: 1}}},
		"relation past end":  {Generation: 1, pgAnchor: anchor, pgProgress: pgProgress{Rel: 2}},
	} {
		if _, err := parseBaselineCursor(cursorPosition(t, c)); err == nil {
			t.Errorf("%s: accepted %+v", name, c)
		}
	}
	for name, raw := range map[string]string{
		"unknown anchor field": `{"generation":1,"seq":0,"anchor":{"lsn":"0/10","snapshot":"7:7:","pages":4,"relations":[],"extra":1},"token":{"rel":0,"next":0}}`,
		"owed without merge":   `{"generation":1,"seq":1,"anchor":{"lsn":"0/10","snapshot":"7:7:","pages":4,"relations":[]},"token":{"rel":0,"next":0},"owed":true}`,
		"no token":             `{"generation":1,"seq":0,"anchor":{"lsn":"0/10","snapshot":"7:7:","pages":4,"relations":[]}}`,
	} {
		if _, err := parseBaselineCursor(filament.Position{Codec: BaselineCodec, Value: []byte(raw)}); err == nil {
			t.Errorf("%s: accepted %s", name, raw)
		}
	}
}

func TestSnapshotSeesDecodedTransactions(t *testing.T) {
	// Full xids in epoch 1 (4294967296 + n): xmin 104, xmax 114, 106 and 109
	// running. pgoutput carries the low 32 bits.
	snap, err := parsePgSnapshot("4294967400:4294967410:4294967402,4294967405")
	if err != nil {
		t.Fatal(err)
	}
	for xid, want := range map[uint32]bool{
		100:                 true,  // below xmin
		104:                 true,  // at xmin, finished
		106:                 false, // running
		109:                 false, // running
		110:                 true,  // below xmax, finished
		114:                 false, // at xmax: not yet started
		5000:                false, // started later
		1<<32 + 115 - 1<<31: true,  // two billion before xmax
	} {
		if got := snap.sees(xid); got != want {
			t.Errorf("sees(%d) = %v, want %v", xid, got, want)
		}
	}
	if _, err := parsePgSnapshot("1:2"); err == nil {
		t.Error("accepted a malformed snapshot")
	}
	if empty, err := parsePgSnapshot("5:5:"); err != nil || len(empty.xip) != 0 {
		t.Errorf("empty xip = %+v %v", empty, err)
	}
}

// Below the floor a transaction applies exactly when the anchor's snapshot
// does not see it. Above, the snapshot is never asked, however far ids have
// moved on since.
func TestAnchorAppliesWhatItsSnapshotMisses(t *testing.T) {
	run := pgCDCRun{inTxn: true, floors: map[string]cdcPosition{}, anchors: map[string]pgSnapshot{}}
	run.unanchor("t")
	run.xid, run.commitLSN = 102, 0x20
	if run.pastFloor("t", run.floorPosition(0)) {
		t.Fatal("applied a change before the anchor")
	}
	if err := run.anchor("t", baselineCursor{pgAnchor: pgAnchor{LSN: "0/10", Snapshot: "102:105:102"}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		xid    uint32
		commit pglogrepl.LSN
		want   bool
	}{{101, 0xf, false}, {102, 0xf, true}, {103, 0xf, false}, {105, 0xf, true}, {103, 0x10, true}, {1 << 31, 0x99, true}} {
		run.xid, run.commitLSN = c.xid, c.commit
		if got := run.pastFloor("t", run.floorPosition(0)); got != c.want {
			t.Errorf("xid %d committed at %s applies = %v, want %v", c.xid, c.commit, got, c.want)
		}
	}
}

func TestLayoutDrift(t *testing.T) {
	const int8OID, textOID = 20, 25
	table := &cdcTable{pks: []string{"id"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64, Native: "int8"}, {Name: "value", Logical: rowmodel.LogicalString, Native: "text"},
	}}}
	column := func(name string, oid uint32) *pglogrepl.RelationMessageColumn {
		return &pglogrepl.RelationMessageColumn{Name: name, DataType: oid}
	}
	for name, c := range map[string]struct {
		columns    []*pglogrepl.RelationMessageColumn
		key, drift bool
	}{
		"same":          {[]*pglogrepl.RelationMessageColumn{column("id", int8OID), column("value", textOID)}, false, false},
		"extra column":  {[]*pglogrepl.RelationMessageColumn{column("id", int8OID), column("value", textOID), column("gone", textOID)}, false, false},
		"column absent": {[]*pglogrepl.RelationMessageColumn{column("id", int8OID)}, false, true},
		"key retyped":   {[]*pglogrepl.RelationMessageColumn{column("id", textOID), column("value", textOID)}, true, true},
	} {
		key, drift := layoutDrift(&pglogrepl.RelationMessage{Columns: c.columns}, table)
		if key != c.key || (drift != nil) != c.drift {
			t.Errorf("%s: key=%v drift=%v, want %v %v", name, key, drift, c.key, c.drift)
		}
	}
}

// A transaction the server shows as committed is dropped. One still hidden,
// as behind a synchronous standby, stays for the next window to wait for.
func TestBaselineSettledTransactions(t *testing.T) {
	work := &baselineWork{tables: map[string]*baselineTable{"t": {}}}
	for _, xid := range []uint32{99, 102, 103, 105} {
		work.applied(xid)
	}
	work.settled(pgSnapshot{xmin: 102, xmax: 105, xip: []uint64{102}})
	if !slices.Equal(work.recent, []uint32{102, 105}) {
		t.Fatalf("recent = %v, want the hidden 102 and the later 105", work.recent)
	}
}

func TestToastWindowRequiresCompleteCoverage(t *testing.T) {
	s := &walSession{repair: &toastWindow{through: 100, writers: map[uint32]struct{}{71: {}}, touched: map[toastKey]bool{}}}
	if err := s.finishRepair(99); err != nil || !s.HoldCut() {
		t.Fatalf("cut before the snapshot writer: %v", err)
	}
	s.txn = "71"
	if err := s.finishRepair(101); err != nil || !s.HoldCut() {
		t.Fatalf("cut inside a transaction: %v", err)
	}
	s.txn = ""
	// An xmin from a savepoint never appears as a top-level xid.
	if err := s.finishRepair(100); err != nil || s.HoldCut() {
		t.Fatalf("did not release at the WAL fence: %v", err)
	}
	key := toastKey{"jobs", "42"}
	s.repair = &toastWindow{through: 100, touched: map[toastKey]bool{key: true}, missing: 1}
	if err := s.finishRepair(99); err != nil || !s.HoldCut() {
		t.Fatalf("cut before a required delete: %v", err)
	}
	if err := s.finishRepair(100); err == nil || s.HoldCut() {
		t.Fatal("missing predecessor without delete must fail and release")
	}
	s.repair = &toastWindow{through: 100, touched: map[toastKey]bool{key: true}, missing: 1}
	s.repair.touch(toastKey{"other", "42"}, true)
	if s.repair.missing != 1 {
		t.Fatal("delete on another table cleared the dependency")
	}
	s.repair.touch(key, true)
	if err := s.finishRepair(99); err != nil || s.HoldCut() {
		t.Fatalf("held after the delete committed: %v", err)
	}
}
