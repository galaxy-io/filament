package sqlfold

import (
	"database/sql"
	"fmt"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/galaxy-io/filament/rowmodel"
)

// Exercise the common window query, including the aliases used when SQL
// Server stages by column number. Duplicate targets model warehouses where
// key constraints can be informational.
func TestLatestAssignments(t *testing.T) {
	for _, bigQuery := range []bool{false, true} {
		t.Run(fmt.Sprintf("bigquery=%t", bigQuery), func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			db.SetMaxOpenConns(1)
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Exec(q, args...); err != nil {
					t.Fatalf("%v in %s", err, q)
				}
			}
			exec("CREATE TABLE dst(tenant TEXT, id INT, a TEXT, b TEXT)")
			exec("INSERT INTO dst VALUES ('one',1,'A','B'),('two',1,'other','keep'),('one',4,'old','old'),('one',5,'dup','dup'),('one',5,'dup','dup'),('one',6,'old','old')")
			exec("CREATE TABLE stage(k1 TEXT,k2 INT,x TEXT,y TEXT,op INT,ord INT,mask TEXT)")
			const ins, upd, del = rowmodel.OpInsert, rowmodel.OpUpdate, rowmodel.OpDelete
			for i, r := range []struct {
				tenant string
				id     int
				x, y   any
				op     rowmodel.Operation
				mask   string
			}{
				{"one", 1, "early", nil, upd, "0001"},
				{"two", 1, nil, nil, upd, "0001"},
				{"one", 1, nil, "late", upd, "0010"},
				{"two", 1, nil, nil, upd, "0011"},
				{"one", 2, nil, "missing", upd, "0010"},
				{"one", 3, "base", "other", ins, ""},
				{"one", 3, nil, "after", upd, "0010"},
				{"one", 4, nil, nil, del, ""},
				{"one", 4, nil, "invalid", upd, "0010"},
				{"one", 5, nil, "ambiguous", upd, "0010"},
				{"one", 6, nil, nil, del, ""},
				{"one", 6, "new", "new", ins, ""},
				{"one", 6, "last", nil, upd, "0001"},
				{"one", 7, nil, nil, upd, "0011"},
				{"one", 7, nil, nil, del, ""},
			} {
				exec("INSERT INTO stage VALUES(?,?,?,?,?,?,?)", r.tenant, r.id, r.x, r.y, r.op, i, r.mask)
			}
			plan := Plan{Stage: "stage", Target: "dst", Columns: []string{"k1", "k2", "x", "y"}, Destination: []string{"tenant", "id", "a", "b"}, Keys: []string{"k1", "k2"}, Op: "op", Ord: "ord", Mask: "mask", Fields: Fields{2: true, 3: true}, BigQuery: bigQuery}
			exec("CREATE TEMP TABLE folded AS " + plan.Query())
			var invalid int
			if err := db.QueryRow(plan.Check("folded")).Scan(&invalid); err != nil || invalid != 4 {
				t.Fatalf("invalid rows %d, error %v", invalid, err)
			}
			for _, q := range []string{
				"k1='one' AND k2=1 AND x='early' AND y='late'",
				"k1='two' AND k2=1 AND x IS NULL AND y='keep'",
				"k2=3 AND x='base' AND y='after'",
				"k2=6 AND x='last' AND y='new'",
				fmt.Sprintf("k2=7 AND op=%d", del),
			} {
				var n int
				if err := db.QueryRow("SELECT COUNT(*) FROM folded WHERE mask=0 AND " + q).Scan(&n); err != nil || n != 1 {
					t.Errorf("expected one valid row matching %s, got %d: %v", q, n, err)
				}
			}
		})
	}
}

func TestMaskName(t *testing.T) {
	fields := []rowmodel.Field{{Name: "_FILAMENT_INHERIT"}, {Name: "_filament_inherit_"}}
	if got := MaskName(fields); got != "_filament_inherit__" {
		t.Fatal(got)
	}
}
