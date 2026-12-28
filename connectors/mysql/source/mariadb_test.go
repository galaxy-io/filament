package mysql

import (
	"context"
	"encoding/hex"
	"slices"
	"testing"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

func mariadbSet(t *testing.T, text string) gomysql.GTIDSet {
	t.Helper()
	set, err := flavorMariaDB.parseGTIDSet(text)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func TestMariaDBGTIDPositions(t *testing.T) {
	// A union keeps the later sequence of each domain, whichever side holds it.
	union, err := flavorMariaDB.unionGTID(mariadbSet(t, "0-1-5,1-1-9"), mariadbSet(t, "0-1-8,1-1-2,2-3-1"))
	if err != nil || union.String() != "0-1-8,1-1-9,2-3-1" {
		t.Fatalf("union = %v, %v", union, err)
	}
	for _, c := range []struct {
		checkpoint, server string
		ok                 bool
	}{
		{"0-1-5", "0-1-5", true},
		{"0-1-5", "0-1-9,1-1-1", true},
		{"0-1-5", "0-2-9", true},
		{"", "0-1-9", true},
		{"0-1-5", "0-1-4", false},
		{"0-1-5", "0-2-5", false},
		{"0-1-5,1-1-1", "0-1-9", false},
		{"0-1-5", "", false},
	} {
		if err := checkNotBehind(mariadbSet(t, c.checkpoint), mariadbSet(t, c.server)); (err == nil) != c.ok {
			t.Errorf("checkpoint %q, server %q: %v", c.checkpoint, c.server, err)
		}
	}
}

// A MariaDB group folds by its GTID event's flags, a group a reconnect sends
// again is skipped, and a sequence that went back fails.
func TestMariaDBGroups(t *testing.T) {
	gtid := func(seq uint64, flags byte) *replication.MariadbGTIDEvent {
		return &replication.MariadbGTIDEvent{GTID: gomysql.MariadbGTID{ServerID: 1, SequenceNumber: seq}, Flags: flags}
	}
	g := &gtidStream{committed: mariadbSet(t, "0-1-10")}
	run := &cdcRun{}
	begin := func(e *replication.MariadbGTIDEvent) error {
		_, err := g.beginMariaDB(context.Background(), &Source{flavor: flavorMariaDB}, run, e)
		return err
	}
	if err := begin(gtid(11, mariadbPreparedXA)); err != nil || !run.xa || g.resent {
		t.Fatalf("group 11: xa %t resent %t %v", run.xa, g.resent, err)
	}
	if err := g.fold(); err != nil || g.committed.String() != "0-1-11" {
		t.Fatalf("committed %s %v", g.committed, err)
	}
	if err := begin(gtid(11, 0)); err != nil || !g.resent || run.xa {
		t.Fatalf("resent group 11: resent %t %v", g.resent, err)
	}
	if err := begin(gtid(12, replication.BINLOG_MARIADB_FL_STANDALONE)); err != nil || g.resent || !g.standalone {
		t.Fatalf("group 12: resent %t standalone %t %v", g.resent, g.standalone, err)
	}
	if err := g.fold(); err != nil {
		t.Fatal(err)
	}
	if err := begin(gtid(3, 0)); err == nil {
		t.Fatal("a sequence that went back was accepted")
	}
}

func TestMariaDBFixedWidthValues(t *testing.T) {
	cols := []column{
		{name: "u", dataType: "uuid", fullType: "uuid"},
		{name: "a", dataType: "inet4", fullType: "inet4"},
		{name: "b", dataType: "binary", fullType: "binary(4)"},
	}
	var got []string
	for i, raw := range [][]byte{{0x12, 0x3e}, {10, 0, 0}, {'A'}} {
		text, err := flavorMariaDB.columnType(cols[i]).binlog(string(raw))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(text))
	}
	want := []string{"123e0000-0000-0000-0000-000000000000", "10.0.0.0", "A\x00\x00\x00"}
	if !slices.Equal(got, want) {
		t.Fatalf("values = %q, want %q", got, want)
	}
	if _, err := binlogFixed(2, rawValue)("abc"); err == nil {
		t.Fatal("a value wider than its column was accepted")
	}
}

// The expected forms are what MariaDB 10.11 and 12.3 print.
func TestMariaDBInet6Text(t *testing.T) {
	for address, want := range map[string]string{
		"00000000000000000000000000000000": "::",
		"00000000000000000000000000000001": "::1",
		"00000000000000000000FFFF01020304": "::ffff:1.2.3.4",
		"00000000000000000000000001020304": "::1.2.3.4",
		"00000000000000000000FFFE01020304": "::fffe:102:304",
		"00010000000000000000000000000000": "1::",
		"00010000000200030004000500060007": "1::2:3:4:5:6:7",
		"20010DB8000000000001000000000001": "2001:db8::1:0:0:1",
		"0064FF9B000000000000000001020304": "64:ff9b::102:304",
	} {
		raw, err := hex.DecodeString(address)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(formatInet6(raw)); got != want {
			t.Errorf("%s = %q, want %q", address, got, want)
		}
	}
}

func TestMariaDBStatements(t *testing.T) {
	orders := rowless{db: "app", table: "orders", partition: true}
	for query, want := range map[string][]rowless{
		"SET STATEMENT max_statement_time=10 FOR TRUNCATE TABLE orders":              {{db: "app", table: "orders"}},
		"SET STATEMENT sql_mode=concat('', 'FOR') FOR truncate orders":               {{db: "app", table: "orders"}},
		"CREATE OR REPLACE TABLE orders (id int)":                                    {{db: "app", table: "orders", replaced: true}},
		"CREATE OR REPLACE TABLE IF NOT EXISTS `app`.`orders` LIKE x":                {{db: "app", table: "orders", replaced: true}},
		"CREATE OR REPLACE TEMPORARY TABLE orders (id int)":                          nil,
		"CREATE OR REPLACE VIEW orders AS SELECT 1":                                  nil,
		"ALTER TABLE IF EXISTS orders DROP PARTITION p1":                             {orders},
		"ALTER ONLINE TABLE IF EXISTS orders WAIT 5 TRUNCATE PARTITION p1":           {orders},
		"ALTER TABLE orders CONVERT PARTITION p1 TO TABLE p_out":                     {orders},
		"ALTER TABLE orders CONVERT TABLE p_in TO PARTITION p2 VALUES LESS THAN (9)": {orders, {db: "app", table: "p_in", partition: true}},
		"ALTER TABLE orders CONVERT TO CHARACTER SET utf8mb4":                        nil,
		"ALTER TABLE orders ADD UNIQUE KEY (a)":                                      nil,
		"ALTER IGNORE TABLE orders ADD UNIQUE KEY (a)":                               {{db: "app", table: "orders", ignored: true}},
		"alter online ignore table if exists app.orders modify s varchar(3)":         {{db: "app", table: "orders", ignored: true}},
		"SET STATEMENT max_statement_time=9 FOR ALTER IGNORE TABLE orders DROP b":    {{db: "app", table: "orders", ignored: true}},
		"ALTER IGNORE TABLE orders CONVERT TABLE p_in TO PARTITION p2 DEFAULT":       {orders, {db: "app", table: "p_in", partition: true}},
		"ALTER TABLE `ignore` ADD c int":                                             nil,
	} {
		got := rowlessTables(withoutSetStatement(statementTokens(query)), "app")
		if !slices.Equal(got, want) {
			t.Errorf("%q = %+v, want %+v", query, got, want)
		}
	}
	if err := flavorMariaDB.checkStatementFormat(withoutSetStatement(statementTokens("SET STATEMENT max_statement_time=1 FOR DELETE FROM orders"))); err == nil {
		t.Error("a statement-based change behind SET STATEMENT was accepted")
	}
}

func TestMariaDBCompressedRowEvents(t *testing.T) {
	if !isWriteRows(replication.MARIADB_WRITE_ROWS_COMPRESSED_EVENT_V1) ||
		!isUpdateRows(replication.MARIADB_UPDATE_ROWS_COMPRESSED_EVENT_V1) ||
		!isDeleteRows(replication.MARIADB_DELETE_ROWS_COMPRESSED_EVENT_V1) {
		t.Fatal("a compressed row event is not read")
	}
}

// MariaDB runs what its own comments hold, which MySQL reads past.
func TestMariaDBExecutableComments(t *testing.T) {
	for _, query := range []string{
		"ALTER TABLE orders /*M!100000 TRUNCATE PARTITION p0 */",
		"/*M! TRUNCATE TABLE orders */",
	} {
		if got := rowlessTables(flavorMariaDB.statementTokens(query), "app"); len(got) != 1 {
			t.Errorf("mariadb %q: tables = %v, want orders", query, got)
		}
		if got := rowlessTables(flavorMySQL.statementTokens(query), "app"); len(got) != 0 {
			t.Errorf("mysql %q: tables = %v, want none", query, got)
		}
	}
}

// Savepoint names MariaDB 10.11 takes for one may be the same, and names it
// tells apart by more than case and accents are not.
func TestSavepointNamesThatMayBeSame(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"E", "É", true},
		{"CAFE", "CAFÉ", true},
		{"S", "ß", true},
		{"Σ", "ϲ", true},
		{"T", "ẗ", true},
		{"甲", "乙", false},
		{"ДО", "ПО", false},
		{"O", "О", false}, // Latin and Cyrillic
		{"कु", "कृ", false},
		{"SP1", "SP2", false},
		{"A", "AA", false},
	} {
		if got := mayBeSame(c.a, c.b); got != c.same {
			t.Errorf("mayBeSame(%q, %q) = %t, want %t", c.a, c.b, got, c.same)
		}
	}
}

// The held events follow savepoints and rollbacks, in memory and in the file
// they move to.
func TestHeldRows(t *testing.T) {
	for name, limit := range map[string]int{"memory": 1 << 10, "file": 1, "moved to a file midway": 2} {
		h := heldRows{limit: limit}
		held := func() string {
			if h.file == nil {
				return string(h.mem)
			}
			got := make([]byte, h.end.size)
			if _, err := h.file.ReadAt(got, 0); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return string(got)
		}
		for i, step := range []struct{ event, statement, want string }{
			{event: "a", want: "a"},
			{statement: "SAVEPOINT `one`", want: "a"},
			{event: "b", want: "ab"},
			{statement: "rollback to `ONE`", want: "a"},
			{event: "c", want: "ac"},
			{statement: "SAVEPOINT `two`", want: "ac"},
			{event: "d", want: "acd"},
			{statement: "ROLLBACK TO `two`", want: "ac"},
			{statement: "COMMIT", want: "ac"},
			{statement: "ROLLBACK", want: ""},
			{event: "e", want: "e"},
			// The quoting is the session's at each statement.
			{statement: "SAVEPOINT `Sp One`", want: "e"},
			{event: "f", want: "ef"},
			{statement: `ROLLBACK TO "sp one"`, want: "e"},
			{statement: "SAVEPOINT b", want: "e"},
			{event: "g", want: "eg"},
			{statement: "ROLLBACK TO `b`", want: "e"},
		} {
			if step.event != "" {
				if err := h.add([]byte(step.event)); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			if err := h.statement(step.statement); err != nil {
				t.Fatalf("%s step %d: %v", name, i, err)
			}
			if got := held(); got != step.want || h.end.events != len(step.want) {
				t.Errorf("%s step %d: held %q as %d events, want %q", name, i, got, h.end.events, step.want)
			}
		}
		if name != "memory" && h.file == nil {
			t.Errorf("%s: nothing moved to a file", name)
		}
		if err := h.statement("ROLLBACK TO `never`"); err == nil || h.end.events != 1 {
			t.Errorf("%s: a rollback to an unknown savepoint = %v, with %d events left", name, err, h.end.events)
		}
		// With nothing held, no name needs telling apart.
		h.reset()
		if err := h.statement("ROLLBACK TO `never`"); err != nil {
			t.Errorf("%s: a rollback with nothing held: %v", name, err)
		}
		// A server that ignores accents takes e and é for one savepoint.
		for _, step := range []struct{ event, statement string }{
			{statement: "SAVEPOINT `e`"}, {event: "h"}, {statement: "SAVEPOINT `é`"}, {event: "i"},
		} {
			if step.event != "" {
				if err := h.add([]byte(step.event)); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
			}
			if err := h.statement(step.statement); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if err := h.statement("ROLLBACK TO `e`"); err == nil {
			t.Errorf("%s: a rollback past a name that may be the same was followed", name)
		}
		if err := h.statement("ROLLBACK TO `é`"); err != nil || h.end.events != 1 {
			t.Errorf("%s: a rollback to the latest of them = %v, with %d events left", name, err, h.end.events)
		}
		h.reset()
		if h.file != nil || h.end != (heldMark{}) || len(h.mem) != 0 {
			t.Errorf("%s: reset left %d bytes", name, h.end.size)
		}
	}
}

func TestDatabaseNameCase(t *testing.T) {
	s := &Source{database: "App"}
	if s.inDatabase("app") {
		t.Error("a server with case-sensitive names matched another database")
	}
	s.foldNames = true
	if !s.inDatabase("app") || s.inDatabase("apps") {
		t.Error("a server that ignores case did not match the database by name")
	}
}
