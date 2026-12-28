package mysql

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
)

func TestMariaDBSourceSpec(t *testing.T) {
	spec := NewMariaDB().Spec()
	if spec.Name != "mariadb" || spec.Stream == nil {
		t.Fatalf("spec %s, stream %v", spec.Name, spec.Stream)
	}
	if want := []filament.ReadMode{filament.ModeFull, filament.ModeIncremental, filament.ModeCDC}; !slices.Equal(spec.Modes, want) {
		t.Fatalf("modes %v, want %v", spec.Modes, want)
	}
	mysql := New().Spec()
	if mysql.Name != "mysql" || mysql.Stream == nil || !slices.Contains(mysql.Modes, filament.ModeCDC) {
		t.Fatalf("mysql spec changed: %#v", mysql)
	}
}

func TestMariaDBStreamNamesItself(t *testing.T) {
	plan, err := NewMariaDB().PlanReplicationStream(filament.ReplicationStreamPlanningRequest{
		Execution:           filament.ExecutionContinuous,
		ReplicationStreamID: "stream",
		Resources:           []string{"orders"},
		Config:              filament.NewConfig(map[string]any{"replication": "cdc"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if kind := plan.ConsumerConfig["kind"]; kind != "mariadb_gtid" {
		t.Errorf("consumer kind = %v", kind)
	}
	for name := range map[string]int{MariaDBPositionCodec: 0, MariaDBBaselineCodec: 0} {
		if _, err := NewMariaDB().Lookup(name, 0); err != nil {
			t.Errorf("mariadb %s: %v", name, err)
		}
		if _, err := New().Lookup(name, 0); err == nil {
			t.Errorf("mysql resolves %s", name)
		}
	}
}

func TestGTIDReadErrorsNameTheServersVariable(t *testing.T) {
	// Nothing listens on port 1, so the read fails.
	db, err := sql.Open("mysql", "u:p@tcp(127.0.0.1:1)/d")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	for f, want := range map[flavor]string{flavorMySQL: "gtid_executed", flavorMariaDB: "gtid_binlog_pos"} {
		_, err := (&Source{flavor: f, db: db}).gtidExecuted(context.Background())
		if err == nil || !strings.Contains(err.Error(), "read "+want) {
			t.Errorf("%s: error = %v, want it to name %s", f.name(), err, want)
		}
	}
}

// A MariaDB binary collation orders a key by its bytes, so windows need not
// merge. MySQL has no such collation.
func TestMariaDBByteOrderedKeys(t *testing.T) {
	for collation, want := range map[string]keyKind{"utf8mb4_nopad_bin": keyBytes, "utf8mb4_0900_bin": keyBytes, "utf8mb4_bin": 0} {
		if got := flavorMariaDB.keyKindOf("varchar", "varchar(20)", collation); got != want {
			t.Errorf("%s: kind = %d, want %d", collation, got, want)
		}
	}
	if got := flavorMySQL.keyKindOf("varchar", "varchar(20)", "utf8mb4_nopad_bin"); got != 0 {
		t.Errorf("mysql nopad: kind = %d, want 0", got)
	}
}

// A quoted name may hold the marker that opens an executable comment, and keeps
// naming its table.
func TestMariaDBCommentMarkerInAName(t *testing.T) {
	for _, name := range []string{"a/*M!b", "orders/*M!"} {
		got := rowlessTables(flavorMariaDB.statementTokens("TRUNCATE TABLE `"+name+"`"), "test")
		if len(got) != 1 || got[0].table != name {
			t.Errorf("tables = %+v, want %s", got, name)
		}
	}
}

// An executable comment ends at the first */ outside a quoted name, a string or
// a comment nested in it.
func TestExecutableCommentEnd(t *testing.T) {
	for query, want := range map[string][]string{
		"/*!100000 TRUNCATE TABLE `a*/b` */":         {"TRUNCATE", "TABLE", "`a*/b`"},
		"/*M!100000 TRUNCATE TABLE `a*/b` */ WAIT 5": {"TRUNCATE", "TABLE", "`a*/b`", "WAIT", "5"},
		"/*! SELECT '*/' /* nested */ */ FROM t":     {"SELECT", "'*/'", "FROM", "t"},
		"DROP /*!40005 TEMPORARY */ TABLE t":         {"DROP", "TEMPORARY", "TABLE", "t"},
		"/* !not run */ TRUNCATE t":                  {"TRUNCATE", "t"},
		"/*!100000 TRUNCATE t":                       {"TRUNCATE", "t"},
		"SELECT 2 * /* c */ 3":                       {"SELECT", "2", "*", "3"},
	} {
		if got := flavorMariaDB.statementTokens(query); !slices.Equal(got, want) {
			t.Errorf("tokens of %q = %q, want %q", query, got, want)
		}
	}
}

// A key bound keeps every fraction digit its column can hold.
func TestDecimalKeyCast(t *testing.T) {
	for typ, want := range map[string]string{
		"decimal(10,2)":                    "CAST(? AS DECIMAL(65,30))",
		"decimal(65,30)":                   "CAST(? AS DECIMAL(65,30))",
		"decimal(38,35)":                   "CAST(? AS DECIMAL(65,35))",
		"decimal(65,38) unsigned zerofill": "CAST(? AS DECIMAL(65,38))",
		"decimal":                          "CAST(? AS DECIMAL(65,30))",
	} {
		if got := castExpr(typ); got != want {
			t.Errorf("%s = %s, want %s", typ, got, want)
		}
	}
}

func TestCapturedTableNameCase(t *testing.T) {
	captured := map[string]bool{"Orders": true}
	s := &Source{}
	if _, ok := capturedName(s, captured, "orders"); ok {
		t.Error("a server with case-sensitive names matched another table")
	}
	s.foldNames = true
	if name, ok := capturedName(s, captured, "orders"); !ok || name != "Orders" {
		t.Errorf("name = %q %t, want Orders", name, ok)
	}
	if _, ok := capturedName(s, captured, "other"); ok {
		t.Error("an uncaptured table matched")
	}
}
