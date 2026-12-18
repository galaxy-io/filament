//go:build integration

package cdc_test

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/galaxy-io/filament/tests/internal/testutil"
)

// guidOrder is the order the source's unit tests expect SQL Server to sort
// these uniqueidentifiers in, which windows of a uniqueidentifier key page by.
var guidOrder = []string{
	"01000000-0000-0000-0000-000000000000",
	"00000001-0000-0000-0000-000000000000",
	"00000000-0100-0000-0000-000000000000",
	"00000000-0001-0000-0000-000000000000",
	"00000000-0000-0100-0000-000000000000",
	"00000000-0000-0001-0000-000000000000",
	"00000000-0000-0000-0001-000000000000",
	"00000000-0000-0000-0100-000000000000",
	"00000000-0000-0000-0000-000000000001",
	"00000000-0000-0000-0000-010000000000",
}

// Windows of a uniqueidentifier key page in SQL Server's order, which Go
// compares changes to their range in. Changes all over the key space while
// the baseline reads it reach an append destination once each.
func TestSQLServerContinuousGUIDKey(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	values := make([]string, len(guidOrder))
	for i, g := range guidOrder {
		values[i] = "('" + g + "')"
	}
	rows, err := ms.DB.QueryContext(ctx, "SELECT CAST(id AS char(36)) FROM (VALUES "+strings.Join(values, ", ")+") v (id) ORDER BY CAST(id AS uniqueidentifier)")
	if err != nil {
		t.Fatal(err)
	}
	var sorted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		sorted = append(sorted, id)
	}
	_ = rows.Close()
	if !slices.Equal(sorted, guidOrder) {
		t.Fatalf("SQL Server sorts uniqueidentifiers as %v, the source as %v", sorted, guidOrder)
	}

	exec(t, ctx, ms.DB, "CREATE TABLE dbo.guid_rows (id uniqueidentifier PRIMARY KEY, v varchar(200) NOT NULL)",
		`WITH n AS (SELECT TOP (3000) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns a CROSS JOIN sys.all_columns b)
INSERT INTO dbo.guid_rows SELECT NEWID(), 'old' FROM n`)
	enableCapture(t, ctx, ms.DB, "guid_rows")
	src := newSource(t, ctx, ms.DSN, map[string]any{"shard_rows": 300})
	opts := streamOpts("guid-rows", "guid_rows")
	opts.Appends = map[string]bool{"guid_rows": true}
	session, err := src.OpenStream(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	for round, done := 0, false; !done; round++ {
		if round > 400 {
			t.Fatal("the baseline never finished")
		}
		coverage := readEpoch(t, ctx, session, out)
		done = len(coverage.Activated) > 0
		if round%2 == 0 && !done {
			// A row's id picks every 97th row in key order, from a different
			// start each round, so changes fall before, inside and past the
			// window being read.
			exec(t, ctx, ms.DB, fmt.Sprintf(`WITH k AS (SELECT id, ROW_NUMBER() OVER (ORDER BY id) AS n FROM dbo.guid_rows)
UPDATE g SET v = 'u%d' FROM dbo.guid_rows g JOIN k ON k.id = g.id WHERE k.n %% 97 = %d`, round, round%97))
		}
	}
	awaitSource(t, ctx, ms.DB, "guid_rows", session, out)
	// The baseline sends a row once, and only if no change reached it first.
	// The change tables send each change once.
	baseline, changes := map[string]int{}, map[[2]string]int{}
	for _, record := range testutil.DataRecords(out.Records) {
		if record.LSN == "" {
			baseline[record.ID]++
			continue
		}
		changes[[2]string{record.ID, fmt.Sprint(record.LSN, "/", record.Seq)}]++
	}
	for change, n := range changes {
		if n != 1 {
			t.Errorf("change %s of %s sent %d times", change[1], change[0], n)
		}
	}
	for id, n := range baseline {
		if n != 1 {
			t.Errorf("the baseline sent %s %d times", id, n)
		}
	}
}

// A row read by a window and the same row read from the change tables reach
// the destination with the same values, whatever the column's type.
func TestSQLServerContinuousTypes(t *testing.T) {
	t.Parallel()
	ms := cdcServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	columns := []struct{ name, decl, value string }{
		{"c_datetimeoffset", "datetimeoffset(7)", "'2024-02-29T23:59:59.1234567+05:45'"},
		{"c_datetime2", "datetime2(7)", "'2024-02-29T23:59:59.9999999'"},
		{"c_datetime", "datetime", "'2024-02-29T23:59:59.997'"},
		{"c_date", "date", "'0001-01-01'"},
		{"c_time", "time(7)", "'23:59:59.9999999'"},
		{"c_decimal", "decimal(38, 10)", "'-1234567890123456789012345678.0123456789'"},
		{"c_money", "money", "'-922337203685477.5808'"},
		{"c_float", "float", "'1.7976931348623157E308'"},
		{"c_real", "real", "'-3.4E38'"},
		{"c_guid", "uniqueidentifier", "'6F9619FF-8B86-D011-B42D-00C04FC964FF'"},
		{"c_bit", "bit", "1"},
		{"c_nvarchar", "nvarchar(50)", "N'Grüße 😀'"},
		{"c_varchar", "varchar(max)", "REPLICATE(CAST('l' AS varchar(max)), 10000)"},
		{"c_nvarchar_max", "nvarchar(max)", "REPLICATE(CAST(N'é' AS nvarchar(max)), 5000)"},
		{"c_varbinary", "varbinary(max)", "CAST(REPLICATE(CAST('b' AS varchar(max)), 9000) AS varbinary(max))"},
		{"c_binary", "binary(4)", "0x00FF0001"},
		{"c_xml", "xml", "'<a b=\"1\">x</a>'"},
		{"c_hierarchyid", "hierarchyid", "'/1/2/3/'"},
		{"c_variant", "sql_variant", "CAST(42 AS int)"},
		{"c_sparse", "int SPARSE NULL", "7"},
		{"c_null", "int NULL", "NULL"},
	}
	decls := []string{"id int PRIMARY KEY"}
	names := []string{"id"}
	for _, c := range columns {
		decls = append(decls, c.name+" "+c.decl)
		names = append(names, c.name)
	}
	decls = append(decls, "c_computed AS (id * 2)")
	insert := func(id int) string {
		values := []string{fmt.Sprint(id)}
		for _, c := range columns {
			values = append(values, c.value)
		}
		return fmt.Sprintf("INSERT INTO dbo.typed (%s) VALUES (%s)", strings.Join(names, ", "), strings.Join(values, ", "))
	}
	exec(t, ctx, ms.DB, "CREATE TABLE dbo.typed ("+strings.Join(decls, ", ")+")", insert(1))
	enableCapture(t, ctx, ms.DB, "typed")
	src := newSource(t, ctx, ms.DSN, nil)
	session, err := src.OpenStream(ctx, streamOpts("typed", "typed"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close(context.Background()) }()
	out := &collector{}
	defer out.Release()
	for done := false; !done; {
		done = len(readEpoch(t, ctx, session, out).Activated) > 0
	}
	exec(t, ctx, ms.DB, insert(2))
	byID := func() map[string]map[string]string {
		got := map[string]map[string]string{}
		for _, batch := range out.BatchesFor("typed") {
			if batch.Drained || batch.Control != nil {
				continue
			}
			rows := batch.Rows()
			for i := range int(rows.NumRows()) {
				row := map[string]string{}
				var id string
				for c, f := range rows.Schema().Fields() {
					if f.Name == "id" {
						id = rows.Column(c).ValueStr(i)
						continue
					}
					row[f.Name] = rows.Column(c).ValueStr(i)
				}
				got[id] = row
			}
		}
		return got
	}
	for reads := 0; byID()["2"] == nil; reads++ {
		if reads > 100 {
			t.Fatal("the inserted row never arrived")
		}
		readEpoch(t, ctx, session, out)
	}
	got := byID()
	for _, name := range typedColumns(t, ctx, ms.DB) {
		for _, id := range []string{"1", "2"} {
			if _, ok := got[id][name]; !ok {
				t.Errorf("row %s lacks %s", id, name)
			}
		}
	}
	if !maps.Equal(got["1"], got["2"]) {
		t.Errorf("window row %v, change row %v", got["1"], got["2"])
		for name, window := range got["1"] {
			if change := got["2"][name]; change != window {
				t.Errorf("%s: window %q, change %q", name, window, change)
			}
		}
	}
}

// typedColumns lists the typed table's columns a stream reads: all but the
// key and computed columns, which change tables leave out.
func typedColumns(t *testing.T, ctx context.Context, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT name FROM sys.columns WHERE object_id = OBJECT_ID('dbo.typed') AND name <> 'id' AND is_computed = 0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil || len(names) == 0 {
		t.Fatalf("typed columns = %v, %v", names, err)
	}
	return names
}
