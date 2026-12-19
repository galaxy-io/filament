package mysql

import (
	"bytes"
	"errors"
	"testing"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
)

func TestGTIDCodecOrdersByContainment(t *testing.T) {
	const a = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	const b = "4f22fa47-71ca-11e1-9e33-c80aa9429562"
	at := func(set string) filament.Position { return filament.Position{Codec: PositionCodec, Value: []byte(set)} }
	for _, c := range []struct {
		x, y string
		want filament.PositionOrder
	}{
		{a + ":1-5", a + ":1-5", filament.PositionEqual},
		{a + ":1-5", a + ":1-6", filament.PositionBefore},
		{a + ":1-6", a + ":1-5", filament.PositionAfter},
		{"", a + ":1", filament.PositionBefore},
		{a + ":1-5", a + ":1-5," + b + ":1", filament.PositionBefore},
		{a + ":1-5", b + ":1-5", filament.PositionIncomparable},
		{a + ":1-3:5", a + ":1-4", filament.PositionIncomparable},
	} {
		got, err := GTIDCodec{}.Compare(at(c.x), at(c.y))
		if err != nil || got != c.want {
			t.Errorf("Compare(%q, %q) = %v %v, want %v", c.x, c.y, got, err, c.want)
		}
	}
	canonical, err := GTIDCodec{}.Canonicalize(at(a + ":1-3," + a + ":4-6"))
	if err != nil || string(canonical.Value) != a+":1-6" {
		t.Errorf("Canonicalize = %q %v", canonical.Value, err)
	}
	if _, err := (GTIDCodec{}).Canonicalize(at("not a set")); err == nil {
		t.Error("accepted a malformed set")
	}
}

func TestPlanReplicationStream(t *testing.T) {
	cdc := filament.NewConfig(map[string]any{"replication": "cdc"})
	if _, err := New().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{ReplicationStreamID: "s", Config: cdc}); !errors.Is(err, filament.ErrUnsupported) {
		t.Fatalf("bounded plan = %v, want unsupported", err)
	}
	request := filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous, ReplicationStreamID: "a-b", Config: cdc, Resources: []string{"t"}}
	plan, err := New().PlanReplicationStream(request)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := plan.ConsumerConfig["server_id"].(int64)
	if !ok || id < 1<<30 || plan.ConsumerName != "filament_ab" {
		t.Fatalf("plan = %+v", plan)
	}
	other, err := New().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous, ReplicationStreamID: "c-d", Config: cdc, Resources: []string{"t"}})
	if err != nil || other.ConsumerConfig["server_id"] == id {
		t.Fatalf("two streams share server_id %v: %v", id, err)
	}
	request.Config = filament.NewConfig(map[string]any{"replication": "cdc", "server_id": 77})
	if plan, err = New().PlanReplicationStream(request); err != nil || plan.ConsumerConfig["server_id"] != int64(77) {
		t.Fatalf("configured server_id: %+v %v", plan.ConsumerConfig, err)
	}
	// A plan bound as planned, or as storage decodes it, configures the
	// source with its server_id.
	for _, planned := range []any{plan.ConsumerConfig["server_id"], uint32(77), float64(77)} {
		bound, err := New().BindReplicationStream(map[string]any{"replication": "cdc"}, filament.ReplicationStream{ConsumerConfig: map[string]any{"server_id": planned}})
		if err != nil {
			t.Fatal(err)
		}
		if got := configuredServerID(filament.NewConfig(bound)); got != 77 {
			t.Fatalf("server_id %v (%T) configured %d, want 77", planned, planned, got)
		}
	}
	for _, bad := range []any{nil, float64(1.5), int64(-1), "77"} {
		if _, err := New().BindReplicationStream(nil, filament.ReplicationStream{ConsumerConfig: map[string]any{"server_id": bad}}); err == nil {
			t.Fatalf("server_id %v (%T) bound", bad, bad)
		}
	}
}

func TestOrderKeyMatchesMySQLOrder(t *testing.T) {
	for _, c := range []struct {
		kinds []keyKind
		lo    [][]byte
		hi    [][]byte
	}{
		{[]keyKind{keySigned}, [][]byte{[]byte("-5")}, [][]byte{[]byte("3")}},
		{[]keyKind{keySigned}, [][]byte{[]byte("-9223372036854775808")}, [][]byte{[]byte("9223372036854775807")}},
		{[]keyKind{keyUnsigned}, [][]byte{[]byte("9223372036854775807")}, [][]byte{[]byte("18446744073709551615")}},
		{[]keyKind{keyBytes}, [][]byte{[]byte("a")}, [][]byte{[]byte("a\x00")}},
		{[]keyKind{keyBytes}, [][]byte{[]byte("a\x00")}, [][]byte{[]byte("a\x01")}},
		{[]keyKind{keyBytes}, [][]byte{[]byte("ab")}, [][]byte{[]byte("b")}},
		{[]keyKind{keyBytes, keySigned}, [][]byte{[]byte("a"), []byte("9")}, [][]byte{[]byte("a\x00"), []byte("1")}},
		{[]keyKind{keySigned, keySigned}, [][]byte{[]byte("1"), []byte("9")}, [][]byte{[]byte("2"), []byte("-9")}},
	} {
		lo, err := orderKey(c.kinds, c.lo)
		if err != nil {
			t.Fatal(err)
		}
		hi, err := orderKey(c.kinds, c.hi)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Compare(lo, hi) >= 0 {
			t.Errorf("%q does not order before %q", c.lo, c.hi)
		}
	}
	if _, err := orderKey([]keyKind{keySigned}, [][]byte{nil}); err == nil {
		t.Error("accepted a null key")
	}
}

func TestKeyKindOf(t *testing.T) {
	for _, c := range []struct {
		dataType, columnType, collation string
		want                            keyKind
	}{
		{"bigint", "bigint", "", keySigned},
		{"int", "int unsigned", "", keyUnsigned},
		{"varbinary", "varbinary(16)", "", keyBytes},
		{"varchar", "varchar(20)", "utf8mb4_0900_bin", keyBytes},
		{"varchar", "varchar(20)", "utf8mb4_0900_ai_ci", 0},
		{"varchar", "varchar(20)", "utf8mb4_bin", 0},
		{"char", "char(8)", "utf8mb4_0900_bin", 0},
		{"binary", "binary(16)", "", 0},
		{"datetime", "datetime(6)", "", 0},
	} {
		if got := flavorMySQL.keyKindOf(c.dataType, c.columnType, c.collation); got != c.want {
			t.Errorf("keyKindOf(%s, %s) = %d, want %d", c.columnType, c.collation, got, c.want)
		}
	}
}

func TestBaselineCursorRoundTrip(t *testing.T) {
	c := baselineCursor{
		Generation: 2, Seq: 3,
		baselineAnchor:   baselineAnchor{ID: "x", Keys: []string{"id"}, Types: []string{"bigint"}},
		baselineProgress: baselineProgress{ByteLimit: 8 << 20, Next: []string{"99"}, Hi: []string{"199"}, Since: "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5"},
	}
	g, err := c.generic()
	if err != nil {
		t.Fatal(err)
	}
	back, err := cursorFrom(g)
	if err != nil || back.ByteLimit != c.ByteLimit || back.Since != c.Since || back.Hi[0] != "199" {
		t.Fatalf("round trip = %+v %v", back, err)
	}
	c.Since = ""
	if g, err = c.generic(); err != nil {
		t.Fatal(err)
	}
	if back, err = cursorFrom(g); err != nil || back.Since != "" {
		t.Fatalf("cursor planned at an empty position = %+v %v", back, err)
	}
	c.Merge, c.Since = true, "3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5"
	if g, err = c.generic(); err != nil {
		t.Fatal(err)
	}
	if _, err := cursorFrom(g); err == nil {
		t.Error("accepted a merged cursor with a planned position")
	}
	c.Merge, c.Next = false, []string{"1", "2"}
	if g, err = c.generic(); err != nil {
		t.Fatal(err)
	}
	if _, err := cursorFrom(g); err == nil {
		t.Error("accepted a key of the wrong width")
	}
}

func TestHeldRowsCapsWindowBytes(t *testing.T) {
	s := &Source{pageSize: 10}
	for _, c := range []struct {
		rowBytes int64
		want     int
	}{
		{0, 1000},                    // unknown: a window's rows
		{200, 1000},                  // narrow rows fit
		{s.windowBytes() / 500, 500}, // wide rows: fewer
		{s.windowBytes(), 10},        // a page at least
	} {
		if got := s.heldRows(&baselineTable{rowBytes: c.rowBytes}); got != c.want {
			t.Errorf("rows of %d bytes: %d, want %d", c.rowBytes, got, c.want)
		}
	}
}

// window_mib raises what a window of wide rows holds.
func TestHeldRowsFollowWindowMiB(t *testing.T) {
	s := &Source{pageSize: 10, windowMiB: 256}
	if got := s.heldRows(&baselineTable{rowBytes: 1 << 20}); got != 256 {
		t.Errorf("rows of a MiB in 256 MiB windows: %d, want 256", got)
	}
}

// A session replaying from a window's set reads a server's binlog in that
// server's order. After a failover a new transaction may come before one that
// was certified, and the position after it still holds the certified one.
func TestPositionHoldsTheCertifiedSet(t *testing.T) {
	set := func(s string) *gomysql.MysqlGTIDSet {
		t.Helper()
		g, err := gomysql.ParseMysqlGTIDSet(s)
		if err != nil {
			t.Fatal(err)
		}
		return g.(*gomysql.MysqlGTIDSet)
	}
	const a = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	s := &binlogSession{committed: set(a + ":1"), delivered: set(a + ":1-2"), inflight: a + ":3"}
	at, err := s.after()
	if err != nil {
		t.Fatal(err)
	}
	got, err := flavorMySQL.parsePosition(at)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Contain(set(a+":1-3")) || !set(a+":1-3").Contain(got) {
		t.Fatalf("position after %s:3 = %s, want %s:1-3", a, got, a)
	}
}

// The decoder tracks where in the binlog its events end: a rotate names the
// next file, an event's header its end, and a heartbeat where an idle server
// is.
func TestAdvanceTracksTheBinlogRead(t *testing.T) {
	s := &binlogSession{}
	event := func(e replication.Event, logPos uint32) *replication.BinlogEvent {
		return &replication.BinlogEvent{Header: &replication.EventHeader{LogPos: logPos}, Event: e}
	}
	steps := []struct {
		ev   *replication.BinlogEvent
		want gomysql.Position
	}{
		{event(&replication.RotateEvent{NextLogName: []byte("bin.000002"), Position: 4}, 0), gomysql.Position{Name: "bin.000002", Pos: 4}},
		{event(&replication.QueryEvent{}, 300), gomysql.Position{Name: "bin.000002", Pos: 300}},
		{event(&replication.HeartbeatEvent{Filename: "bin.000002", Offset: 900}, 0), gomysql.Position{Name: "bin.000002", Pos: 900}},
		{event(&replication.HeartbeatEvent{}, 950), gomysql.Position{Name: "bin.000002", Pos: 950}},
		{event(&replication.RotateEvent{NextLogName: []byte("bin.000003"), Position: 4}, 0), gomysql.Position{Name: "bin.000003", Pos: 4}},
	}
	for i, step := range steps {
		s.advance(step.ev)
		if s.read != step.want {
			t.Fatalf("step %d: read %v, want %v", i, s.read, step.want)
		}
	}
	if s.read.Compare(gomysql.Position{Name: "bin.000002", Pos: 99999}) <= 0 {
		t.Fatal("a later file is not past an earlier one")
	}
}

// A table map without signedness leaves an unsigned integer above the signed
// range negative at its column's width, which the decoder corrects before a
// key is ordered or a row is written.
func TestUnsignCorrectsNarrowUnsignedIntegers(t *testing.T) {
	cols := []column{
		{name: "t", dataType: "tinyint", fullType: "tinyint unsigned"},
		{name: "s", dataType: "smallint", fullType: "smallint unsigned"},
		{name: "m", dataType: "mediumint", fullType: "mediumint unsigned"},
		{name: "i", dataType: "int", fullType: "int unsigned"},
		{name: "b", dataType: "bigint", fullType: "bigint unsigned"},
		{name: "signed", dataType: "int", fullType: "int"},
	}
	dec := newRowDecoder(flavorMySQL, "t", cols, nil)
	rows := [][]any{
		{int8(-56), int16(-25536), int32(-6777216), int32(-1294967296), int64(-1), int32(-5)},
		{int8(7), int16(7), int32(7), int32(7), int64(7), nil},
	}
	dec.unsign(rows)
	want := [][]any{
		{uint64(200), uint64(40000), uint64(10000000), uint64(3000000000), uint64(18446744073709551615), int32(-5)},
		{int8(7), int16(7), int32(7), int32(7), int64(7), nil},
	}
	for r := range rows {
		for c := range rows[r] {
			if rows[r][c] != want[r][c] {
				t.Errorf("row %d column %s: got %#v, want %#v", r, cols[c].name, rows[r][c], want[r][c])
			}
		}
	}
	key, err := orderKey([]keyKind{keyUnsigned}, [][]byte{valueBytes(rows[0][3])})
	if err != nil {
		t.Fatal(err)
	}
	hi, _ := orderKey([]keyKind{keyUnsigned}, [][]byte{[]byte("3000000001")})
	if bytes.Compare(key, hi) >= 0 {
		t.Fatal("3000000000 does not order before 3000000001")
	}
	if _, err := orderKey([]keyKind{keyUnsigned}, [][]byte{[]byte("-1")}); err == nil {
		t.Fatal("a negative unsigned key was ordered")
	}
}

func TestReplaySchemaChangeProtectsAppend(t *testing.T) {
	s := &binlogSession{}
	table := &baselineTable{name: "orders", appends: true, cursor: &baselineCursor{}, kinds: []keyKind{keySigned}, dec: &rowDecoder{}}
	event := &replication.RowsEvent{Table: &replication.TableMapEvent{ColumnType: []byte{gomysql.MYSQL_TYPE_LONG}}}
	if err := s.replay(table, replication.WRITE_ROWS_EVENTv2, event); err == nil || table.cursor == nil {
		t.Fatalf("append replay lost its cursor or accepted a schema change: %v", err)
	}
	table.appends = false
	if err := s.replay(table, replication.WRITE_ROWS_EVENTv2, event); err != nil || table.cursor != nil {
		t.Fatalf("replaceable baseline did not restart: %v", err)
	}
}

func TestValidateWindowMiB(t *testing.T) {
	for mib, ok := range map[int]bool{-1: false, 0: false, 1: true, 256: true} {
		cfg := filament.NewConfig(map[string]any{"dsn": "u:p@tcp(localhost:3306)/db", "window_mib": mib})
		if err := New().Validate(cfg); (err == nil) != ok {
			t.Errorf("window_mib %d: %v", mib, err)
		}
	}
}
