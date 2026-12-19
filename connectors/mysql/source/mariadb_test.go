package mysql

import (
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
	if err := g.beginMariaDB(run, gtid(11, mariadbPreparedXA)); err != nil || !run.xa || g.resent {
		t.Fatalf("group 11: xa %t resent %t %v", run.xa, g.resent, err)
	}
	if err := g.fold(); err != nil || g.committed.String() != "0-1-11" {
		t.Fatalf("committed %s %v", g.committed, err)
	}
	if err := g.beginMariaDB(run, gtid(11, 0)); err != nil || !g.resent || run.xa {
		t.Fatalf("resent group 11: resent %t %v", g.resent, err)
	}
	if err := g.beginMariaDB(run, gtid(12, replication.BINLOG_MARIADB_FL_STANDALONE)); err != nil || g.resent || !g.standalone {
		t.Fatalf("group 12: resent %t standalone %t %v", g.resent, g.standalone, err)
	}
	if err := g.fold(); err != nil {
		t.Fatal(err)
	}
	if err := g.beginMariaDB(run, gtid(3, 0)); err == nil {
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

func TestMariaDBRolledBackRows(t *testing.T) {
	var c capturedRows
	steps := []struct {
		statement string
		rows      int // captured rows read before the statement
		want      string
	}{
		{"SAVEPOINT `a`", 1, ""},
		{"ROLLBACK TO `a`", 0, ""},
		{"ROLLBACK TO `a`", 1, "orders"},
		{"SAVEPOINT `A`", 0, ""},
		{"rollback to `a`", 0, ""},
		{"COMMIT", 1, ""},
		{"ROLLBACK TO `never`", 0, "orders"},
		{"ROLLBACK", 0, "orders"},
	}
	for i, step := range steps {
		c.add("orders", step.rows)
		if got := c.statement(step.statement); got != step.want {
			t.Errorf("step %d, %s = %q, want %q", i, step.statement, got, step.want)
		}
	}
	var two capturedRows
	two.statement("SAVEPOINT a")
	two.add("orders", 1)
	two.add("items", 1)
	if got := two.statement("ROLLBACK TO a"); got != "items, orders" {
		t.Errorf("rollback of two tables = %q", got)
	}
	var none capturedRows
	none.add("orders", 0)
	if got := none.statement("ROLLBACK"); got != "" {
		t.Errorf("rollback without captured rows = %q", got)
	}
}

// A run at its row limit reads a MariaDB transaction to its end, which may
// roll the rows back.
func TestRowLimitStops(t *testing.T) {
	if (&gtidStream{flavor: flavorMariaDB, inflight: "0-1-2"}).mayStop() {
		t.Error("mariadb stopped inside a transaction")
	}
	if !(&gtidStream{flavor: flavorMariaDB}).mayStop() {
		t.Error("mariadb did not stop between transactions")
	}
	if !(&gtidStream{inflight: "uuid:2"}).mayStop() {
		t.Error("mysql did not stop at its limit")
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
