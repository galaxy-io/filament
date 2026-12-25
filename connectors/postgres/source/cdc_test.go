package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgxpool"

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

type collectInlet struct{ collect }

func (c *collectInlet) Builder(_ string, _ int, schema rowmodel.Schema) (arrowbatch.RowWriter, error) {
	return arrowbatch.NewBuilder(arrowbatch.Schema(schema), nil, arrowbatch.Options{MaxRows: 10}, &c.collect), nil
}

// A replica identity that leaves out the key logs old rows without it. The
// relation's key flags show it for the table itself. A leaf partition
// published through its root shows it only by the null key in its old rows.
func TestIdentityWithoutKeyStopsTheStream(t *testing.T) {
	const table = "t"
	newRun := func(identity, idFlags uint8) *pgCDCRun {
		run := &pgCDCRun{
			sink: &collectInlet{}, schema: "public", relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{},
			tracked: map[string]*cdcTable{table: {pks: []string{"id"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{
				{Name: "id", Logical: rowmodel.LogicalInt64, Native: "int8"}, {Name: "code", Logical: rowmodel.LogicalString, Native: "text"},
			}}}},
		}
		run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: table, ReplicaIdentity: identity, Columns: []*pglogrepl.RelationMessageColumn{
			{Name: "id", DataType: 20, Flags: idFlags}, {Name: "code", DataType: 25, Flags: 1},
		}})
		return run
	}
	const (
		row = "N\x00\x02t\x00\x00\x00\x011t\x00\x00\x00\x01a"
		old = "K\x00\x02nt\x00\x00\x00\x01b"
		rel = "\x00\x00\x00\x01"
	)
	run := newRun('i', 0)
	for name, change := range map[string]string{"insert": "I" + rel + row, "update": "U" + rel + row, "delete": "D" + rel + old} {
		if _, err := run.process([]byte(change), 0x10); err == nil || !strings.Contains(err.Error(), `replica identity of public.t leaves out primary-key column "id"`) {
			t.Errorf("%s = %v, want the identity refused", name, err)
		}
	}
	run = newRun('d', 1)
	for name, change := range map[string]string{"identity update": "U" + rel + old + row, "delete": "D" + rel + old} {
		if _, err := run.process([]byte(change), 0x10); err == nil || !strings.Contains(err.Error(), `old row of public.t carries no primary-key column "id"`) {
			t.Errorf("%s = %v, want the keyless old row refused", name, err)
		}
	}
	if _, err := run.process([]byte("D"+rel+"K\x00\x02t\x00\x00\x00\x011n"), 0x10); err != nil {
		t.Fatalf("delete with its key = %v", err)
	}
	// A resync reads past what the baseline replaces, even into a destination
	// that keeps its rows.
	for _, run := range []*pgCDCRun{newRun('i', 0), newRun('d', 1)} {
		run.anchors = map[string]pgSnapshot{}
		run.unanchor(table)
		run.retains = map[string]bool{table: true}
		for name, change := range map[string]string{"insert": "I" + rel + row, "identity update": "U" + rel + old + row, "delete": "D" + rel + old} {
			if _, err := run.process([]byte(change), 0x10); err != nil {
				t.Errorf("%s before the baseline = %v", name, err)
			}
		}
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

// A RELATION message sent through a partitioned root carries the root's
// identity. The catalog check after it records a leaf whose identity leaves out
// the key, so an update that changed only the key, which logs no old row, stops
// the stream instead of keeping the old row. A change a baseline replaces still
// passes, and a failed catalog read fails the run.
func TestLeafIdentityWithoutKeyStopsTheStream(t *testing.T) {
	const (
		table  = "t"
		update = "U\x00\x00\x00\x01N\x00\x02t\x00\x00\x00\x012t\x00\x00\x00\x01a"
	)
	newRun := func() *pgCDCRun {
		run := &pgCDCRun{
			sink: &collectInlet{}, schema: "public", relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{},
			tracked: map[string]*cdcTable{table: {pks: []string{"id"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{
				{Name: "id", Logical: rowmodel.LogicalInt64, Native: "int8"}, {Name: "code", Logical: rowmodel.LogicalString, Native: "text"},
			}}}},
		}
		// The root's own identity is the primary key.
		run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: table, ReplicaIdentity: 'd', Columns: []*pglogrepl.RelationMessageColumn{
			{Name: "id", DataType: 20, Flags: 1}, {Name: "code", DataType: 25},
		}})
		return run
	}
	leaf := errors.New("replica identity index of partition public.t_1 leaves out primary-key column \"id\"")
	var asked []string
	refuse := func(_ context.Context, name string) (error, error) {
		asked = append(asked, name)
		return leaf, nil
	}

	run := newRun()
	if err := run.checkLeaves(t.Context(), refuse); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{table}) {
		t.Fatalf("checked %v, want %s once", asked, table)
	}
	if err := run.checkLeaves(t.Context(), refuse); err != nil || len(asked) != 1 {
		t.Fatalf("second check = %v after %d reads, want nothing left to check", err, len(asked))
	}
	if _, err := run.process([]byte(update), 0x10); !errors.Is(err, leaf) {
		t.Fatalf("update past the floor = %v, want the leaf identity refused", err)
	}

	run = newRun()
	run.anchors = map[string]pgSnapshot{}
	run.unanchor(table)
	if err := run.checkLeaves(t.Context(), refuse); err != nil {
		t.Fatal(err)
	}
	if _, err := run.process([]byte(update), 0x10); err != nil {
		t.Fatalf("update a baseline replaces = %v", err)
	}

	run = newRun()
	down := errors.New("connection refused")
	if err := run.checkLeaves(t.Context(), func(context.Context, string) (error, error) { return nil, down }); !errors.Is(err, down) {
		t.Fatalf("failed catalog read = %v, want it to fail the run", err)
	}
}

// A TOAST repair folds an update into a delete it still owes for the row's
// key. A change the decoder refuses must reach the decoder instead, or the
// repair would absorb an update whose old key never arrives. So would an old
// row that lacks its key, which fails with the identity fix, not a parse error.
func TestRepairLeavesRefusedChangesToTheDecoder(t *testing.T) {
	const (
		table = "t"
		rel   = "\x00\x00\x00\x01"
		// update moves its row to key 2 and logs no old row, as an identity
		// without the key does for an update that changes only the key.
		update = "U" + rel + "N\x00\x02t\x00\x00\x00\x012t\x00\x00\x00\x01a"
		// toastMove moves key 1 to key 2 and leaves code unchanged.
		toastMove = "U" + rel + "K\x00\x02t\x00\x00\x00\x011nN\x00\x02t\x00\x00\x00\x012u"
		keyless   = "K\x00\x02nt\x00\x00\x00\x01b"
	)
	moved := toastKey{table, "2"}
	newSession := func(identity, idFlags uint8) (*walSession, *toastWriter) {
		w := &toastWriter{}
		run := &pgCDCRun{
			schema: "public", inTxn: true, commitLSN: 0x10, relations: map[uint32]*cdcRelation{}, floors: map[string]cdcPosition{},
			partialUpdates: map[string]bool{table: true}, retains: map[string]bool{table: true},
			tracked: map[string]*cdcTable{table: {writer: w, anchorID: "anchor", copyThrough: 0x100, pks: []string{"id"}, schema: rowmodel.Schema{Fields: []rowmodel.Field{
				{Name: "id", Logical: rowmodel.LogicalInt64, Native: "int8"}, {Name: "code", Logical: rowmodel.LogicalString, Native: "text"},
			}}}},
		}
		run.rememberRelation(&pglogrepl.RelationMessage{RelationID: 1, Namespace: "public", RelationName: table, ReplicaIdentity: identity, Columns: []*pglogrepl.RelationMessageColumn{
			{Name: "id", DataType: 20, Flags: idFlags}, {Name: "code", DataType: 25, Flags: 1},
		}})
		// The repair owes a delete for key 2, so it folds an update to key 2.
		repair := &toastWindow{through: 0x100, touched: map[toastKey]bool{moved: true}, missing: 1, writers: map[uint32]struct{}{}}
		return &walSession{decoder: run, repair: repair}, w
	}
	// apply runs the TOAST repair, then the decoder. decodeEvent also runs
	// checkLeaves after the decoder, which needs a source, so the leaf case
	// records its refusal with checkLeaves before the change instead.
	apply := func(s *walSession, change string) (bool, error) {
		msg, err := pglogrepl.Parse([]byte(change))
		if err != nil {
			t.Fatal(err)
		}
		covered, err := s.reconcileToast(t.Context(), msg, 0x20)
		if err != nil || covered {
			return covered, err
		}
		_, err = s.decoder.processMessage(msg, 0x20)
		return false, err
	}
	untouched := func(name string, s *walSession, w *toastWriter) {
		t.Helper()
		if s.repair.missing != 1 || !s.repair.touched[moved] || len(w.meta) != 0 {
			t.Errorf("%s: repair missing=%d touched=%v rows=%d, want the repair untouched and no row", name, s.repair.missing, s.repair.touched, len(w.meta))
		}
	}

	s, _ := newSession('d', 1)
	if covered, err := apply(s, update); err != nil || !covered {
		t.Fatalf("update under a valid identity = %v, %v, want it folded into the repair", covered, err)
	}

	s, w := newSession('i', 0)
	if covered, err := apply(s, update); covered || err == nil || !strings.Contains(err.Error(), `replica identity of public.t leaves out primary-key column "id"`) {
		t.Errorf("update under a refused table identity = %v, %v, want the identity refused", covered, err)
	}
	untouched("table identity", s, w)

	leaf := errors.New("replica identity index of partition public.t_1 leaves out primary-key column \"id\"")
	for name, change := range map[string]string{"update": update, "key move with unchanged TOAST": toastMove} {
		s, w := newSession('d', 1)
		// The check that followed the RELATION message refused the leaf.
		if err := s.decoder.checkLeaves(t.Context(), func(context.Context, string) (error, error) { return leaf, nil }); err != nil {
			t.Fatal(err)
		}
		if covered, err := apply(s, change); covered || !errors.Is(err, leaf) {
			t.Errorf("%s under a refused leaf identity = %v, %v, want the leaf identity refused", name, covered, err)
		}
		untouched(name, s, w)
	}

	for name, change := range map[string]string{"update": "U" + rel + keyless + "N\x00\x02t\x00\x00\x00\x012t\x00\x00\x00\x01a", "delete": "D" + rel + keyless} {
		s, w := newSession('d', 1)
		if covered, err := apply(s, change); covered || err == nil || !strings.Contains(err.Error(), `old row of public.t carries no primary-key column "id"`) {
			t.Errorf("%s with a keyless old row = %v, %v, want the keyless old row refused", name, covered, err)
		}
		untouched(name, s, w)
	}
}

// A TOAST repair snapshot can hold the pool's only connection until the
// decoder reaches the repair's end, and the decoder waits on the leaf check. So
// the check reads through the pool only when no repair is open, and otherwise
// dials a connection of its own instead of waiting on the pool.
func TestLeafCheckDuringRepairDoesNotWaitOnThePool(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var dials atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			_ = conn.Close()
		}
	}()
	cfg, err := pgxpool.ParseConfig("postgres://filament@" + ln.Addr().String() + "/filament?sslmode=disable&connect_timeout=5")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	session := &walSession{source: &Source{pool: pool, schema: "public"}}

	catalog, err := session.catalog(t.Context())
	if err != nil || catalog != catalogQuerier(pool) {
		t.Fatalf("catalog without a repair = %T, %v, want the pool", catalog, err)
	}

	session.repair = &toastWindow{}
	if _, err := session.catalog(t.Context()); err == nil || !strings.Contains(err.Error(), "connect for a catalog read") {
		t.Fatalf("catalog during a repair = %v, want its own connection dialed", err)
	}
	if dials.Load() != 1 || pool.Stat().TotalConns() != 0 {
		t.Fatalf("dialed %d connections with %d from the pool, want 1 of its own", dials.Load(), pool.Stat().TotalConns())
	}
}
