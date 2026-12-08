package mysql

import (
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/decimal128"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/connectors/internal/dbconfig"
	"github.com/galaxy-io/filament/rowmodel"
)

func TestColumnType(t *testing.T) {
	tests := []struct {
		name  string
		field rowmodel.Field
		same  bool
		want  string
	}{
		{"bool", rowmodel.Field{Logical: rowmodel.LogicalBool}, false, "tinyint(1)"},
		{"int16", rowmodel.Field{Logical: rowmodel.LogicalInt16}, false, "smallint"},
		{"bounded decimal", rowmodel.Field{Logical: rowmodel.LogicalDecimal, Precision: 12, Scale: 2}, false, "decimal(12,2)"},
		{"unbounded decimal", rowmodel.Field{Logical: rowmodel.LogicalDecimal}, false, "decimal(65,30)"},
		{"string default", rowmodel.Field{Logical: rowmodel.LogicalString, Native: "character varying(20)"}, false, "longtext"},
		{"same engine keeps native", rowmodel.Field{Logical: rowmodel.LogicalString, Native: "varchar(64)"}, true, "varchar(64)"},
		{"timestamptz avoids 2038 range", rowmodel.Field{Logical: rowmodel.LogicalTimestampTZ}, false, "datetime(6)"},
		{"json", rowmodel.Field{Logical: rowmodel.LogicalJSON}, false, "json"},
		{"array is literal text", rowmodel.Field{Logical: rowmodel.LogicalArray, Native: "text[]"}, false, "longtext"},
		{"uuid", rowmodel.Field{Logical: rowmodel.LogicalUUID}, false, "char(36)"},
		{"unknown", rowmodel.Field{}, false, "longtext"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := columnType(tt.field, tt.same); got != tt.want {
				t.Fatalf("columnType() = %q, want %q", got, tt.want)
			}
		})
	}
}

type collect struct{ chunks []*arrowbatch.Batch }

func (c *collect) Chunk(ch *arrowbatch.Batch) error { c.chunks = append(c.chunks, ch); return nil }
func (c *collect) Drained(rowmodel.Meta, int) error { return nil }

func TestLoadPayload(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "name", Logical: rowmodel.LogicalString, Nullable: true},
		{Name: "amt", Logical: rowmodel.LogicalDecimal, Precision: 10, Scale: 2},
		{Name: "raw", Logical: rowmodel.LogicalBytes},
		{Name: "at", Logical: rowmodel.LogicalTimestamp},
		{Name: "ok", Logical: rowmodel.LogicalBool},
	}}
	schema := arrowbatch.Schema(rs)
	c := &collect{}
	b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 4}, c)
	b.Int64(1)
	b.String("a\tb\\c\nd")
	b.Decimal(decimal128.FromI64(150))
	b.Bytes([]byte{0, '\t', 0xff})
	b.Timestamp(1704067200_000000)
	b.Bool(true)
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	b.Int64(2)
	b.Null()
	b.Decimal(decimal128.FromI64(-5))
	b.Bytes(nil)
	b.Timestamp(0)
	b.Bool(false)
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	rows := c.chunks[0].Rows()
	payload, payloadCRC := newLoader(schema, []int{0, 1, 2, 3, 4, 5}).encode(rows, nil, nil)
	got := string(payload)
	want := "1\ta\\tb\\\\c\\nd\t1.50\t\\0\\t\xff\t2024-01-01 00:00:00\t1\n" +
		"2\t\\N\t-0.05\t\t1970-01-01 00:00:00\t0\n"
	if got != want {
		t.Fatalf("payload\n got %q\nwant %q", got, want)
	}
	if err := verifyLoadChecksum(payload, payloadCRC); err != nil {
		t.Fatalf("payload checksum: %v", err)
	}
	// A merge stage row ends with its position in the batch and its operation.
	staged, _ := newLoader(schema, []int{0}).encode(rows, []int{1}, func(int) rowmodel.Operation { return rowmodel.OpDelete })
	if got, want := string(staged), "2\t1\t"+strconv.Itoa(int(rowmodel.OpDelete))+"\n"; got != want {
		t.Fatalf("staged payload = %q, want %q", got, want)
	}
	sql := loadSQL("filament-1", "`db`.`t`", []string{"`id`", "`name`", "`doc`"}, []bool{false, false, true}, true)
	want = "LOAD DATA LOCAL INFILE 'Reader::filament-1' REPLACE INTO TABLE `db`.`t` CHARACTER SET binary FIELDS TERMINATED BY '\\t' ESCAPED BY '\\\\' LINES TERMINATED BY '\\n' (`id`, `name`, @filament_2) SET `doc` = CONVERT(@filament_2 USING utf8mb4)"
	if sql != want {
		t.Fatalf("load SQL\n got %s\nwant %s", sql, want)
	}
	payload[len(payload)-1] ^= 1
	if err := verifyLoadChecksum(payload, payloadCRC); err == nil {
		t.Fatal("checksum accepted mutated LOAD DATA payload")
	}
}

func TestMergeStatements(t *testing.T) {
	tbl := &table{qualified: "`db`.`t`", idents: []string{"`a`", "`b`", "`v`"}, keyIdx: []int{0, 1}, json: []bool{false, false, true}}
	fields := []rowmodel.Field{{Name: "a"}, {Name: "b"}, {Name: "v"}}
	// Text columns take the live table's collation, others none.
	collations := map[string]string{"b": "utf8mb4_bin", "v": "utf8mb4_bin"}
	tbl.prepareMerge("t", fields, []string{"bigint", "varchar(20)", "json"}, collations)
	if want := "CREATE TEMPORARY TABLE IF NOT EXISTS `_filament_t_merge` (`a` bigint NULL, `b` varchar(20) COLLATE utf8mb4_bin NULL, `v` json NULL, `_filament_ord` INT NOT NULL, `_filament_op` TINYINT NOT NULL)"; tbl.mergeTempSQL != want {
		t.Fatalf("temp DDL\n got %s\nwant %s", tbl.mergeTempSQL, want)
	}
	if !slices.Equal(tbl.mergeIdents, []string{"`a`", "`b`", "`v`", "`_filament_ord`", "`_filament_op`"}) || !slices.Equal(tbl.mergeJSON, []bool{false, false, true, false, false}) {
		t.Fatalf("load columns %v %v", tbl.mergeIdents, tbl.mergeJSON)
	}
	del := strconv.Itoa(int(rowmodel.OpDelete))
	window := "ROW_NUMBER() OVER (PARTITION BY `a`, `b` ORDER BY `_filament_ord` DESC) AS filament_rn FROM `_filament_t_merge`) AS ranked WHERE filament_rn = 1) AS s"
	for _, tc := range []struct{ sql, prefix, suffix string }{
		{tbl.mergeDeleteSQL, "DELETE t FROM `db`.`t` AS t JOIN (SELECT `a`, `b`, `_filament_op` FROM (SELECT `a`, `b`, `_filament_op`, ", " ON t.`a` = s.`a` AND t.`b` = s.`b` WHERE s.`_filament_op` = " + del},
		{tbl.mergeUpsertSQL, "REPLACE INTO `db`.`t` (`a`, `b`, `v`) SELECT `a`, `b`, `v` FROM (SELECT `a`, `b`, `v`, `_filament_op` FROM (SELECT `a`, `b`, `v`, `_filament_op`, ", " WHERE s.`_filament_op` <> " + del},
	} {
		if !strings.HasPrefix(tc.sql, tc.prefix) || !strings.HasSuffix(tc.sql, tc.suffix) || !strings.Contains(tc.sql, window) {
			t.Errorf("fold statement:\n%s", tc.sql)
		}
	}
	if want := "DELETE t FROM `db`.`t` AS t JOIN `_filament_t_merge` AS s ON t.`a` = s.`a` AND t.`b` = s.`b`"; tbl.directDeleteSQL != want {
		t.Errorf("direct delete\n got %s\nwant %s", tbl.directDeleteSQL, want)
	}
}

func TestExactKeys(t *testing.T) {
	fields := []rowmodel.Field{
		{Name: "a", Logical: rowmodel.LogicalInt64},
		{Name: "b", Logical: rowmodel.LogicalInt32},
		{Name: "s", Logical: rowmodel.LogicalString},
		{Name: "d", Logical: rowmodel.LogicalDecimal, Precision: 10},
	}
	live := map[string]string{"a": "bigint", "b": "INT", "s": "varchar", "d": "decimal"}
	for _, tc := range []struct {
		name   string
		keyIdx []int
		live   map[string]string
		want   bool
	}{
		{"integers", []int{0, 1}, live, true},
		{"text key", []int{0, 2}, live, false},
		{"decimal key", []int{3}, live, false},
		{"integer kept in a text column", []int{0}, map[string]string{"a": "varchar"}, false},
		{"integer kept in a float column", []int{0}, map[string]string{"a": "double"}, false},
		{"column missing from the live table", []int{0}, map[string]string{}, false},
		{"too many key columns", []int{0, 1, 0, 1, 0}, live, false},
		{"no key", nil, live, false},
	} {
		if got := exactKeys(fields, tc.keyIdx, tc.live); got != tc.want {
			t.Errorf("%s: exactKeys = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLastRows(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "k", Logical: rowmodel.LogicalInt64},
		{Name: "g", Logical: rowmodel.LogicalInt16},
		{Name: "v", Logical: rowmodel.LogicalInt64, Nullable: true},
	}}
	ins, upd, del := rowmodel.OpInsert, rowmodel.OpUpdate, rowmodel.OpDelete
	rows := []struct {
		k  int64
		g  int16
		op rowmodel.Operation
	}{
		{1, 0, ins}, // 0: superseded by 2
		{1, 1, ins}, // 1: last for (1,1), a different key from (1,0)
		{1, 0, del}, // 2: last for (1,0), a delete
		{2, 0, del}, // 3: superseded by 4
		{2, 0, upd}, // 4: re-inserted after its delete
		{3, 0, upd}, // 5: superseded by 6
		{3, 0, upd}, // 6: last update wins
		{-4, 0, del},
	}
	c := &collect{}
	bld := arrowbatch.NewBuilder(arrowbatch.Schema(rs), nil, arrowbatch.Options{MaxRows: 64}, c)
	for _, r := range rows {
		bld.Int64(r.k)
		bld.Int16(r.g)
		bld.Null()
		if err := bld.EndRow(rowmodel.Meta{Op: r.op}); err != nil {
			t.Fatal(err)
		}
	}
	if err := bld.Flush(); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	tbl := &table{keyIdx: []int{0, 1}}
	deletes, upserts := tbl.lastRows(c.chunks[0])
	if !slices.Equal(deletes, []int{2, 7}) || !slices.Equal(upserts, []int{1, 4, 6}) {
		t.Fatalf("lastRows = deletes %v, upserts %v; want [2 7], [1 4 6]", deletes, upserts)
	}
}

func TestLoadPayloadUnboundedDecimalSpecials(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "amt", Logical: rowmodel.LogicalDecimal, Nullable: true},
		{Name: "note", Logical: rowmodel.LogicalString},
	}}
	schema := arrowbatch.Schema(rs)
	c := &collect{}
	b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 8}, c)
	for i, v := range []string{"1.5", "NaN", "Infinity", "-Infinity", "nan", "+inf", "-INFINITY"} {
		b.Int64(int64(i + 1))
		b.String(v)
		b.String(v)
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Flush(); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	payload, _ := newLoader(schema, []int{0, 1, 2}).encode(c.chunks[0].Rows(), nil, nil)
	got := string(payload)
	want := "1\t1.5\t1.5\n" +
		"2\t\\N\tNaN\n" +
		"3\t\\N\tInfinity\n" +
		"4\t\\N\t-Infinity\n" +
		"5\t\\N\tnan\n" +
		"6\t\\N\t+inf\n" +
		"7\t\\N\t-INFINITY\n"
	if got != want {
		t.Fatalf("payload\n got %q\nwant %q", got, want)
	}
}

// failExec fails the test when a load reaches the server.
type failExec struct{ t *testing.T }

func (e failExec) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	e.t.Fatal("load reached the server")
	return nil, nil
}

func (e failExec) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	e.t.Fatal("load reached the server")
	return nil, nil
}

func TestLoadNotNullUnboundedDecimalSpecials(t *testing.T) {
	rs := rowmodel.Schema{Fields: []rowmodel.Field{
		{Name: "id", Logical: rowmodel.LogicalInt64},
		{Name: "amt", Logical: rowmodel.LogicalDecimal},
	}}
	schema := arrowbatch.Schema(rs)
	for _, v := range []string{"NaN", "Infinity", "-Infinity", "nan", "-inf"} {
		c := &collect{}
		b := arrowbatch.NewBuilder(schema, nil, arrowbatch.Options{MaxRows: 4}, c)
		for i, s := range []string{"1.5", v} {
			b.Int64(int64(i + 1))
			b.String(s)
			if err := b.EndRow(rowmodel.Meta{}); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Flush(); err != nil {
			t.Fatal(err)
		}
		batch := c.chunks[0]
		tbl := &table{idents: []string{"`id`", "`amt`"}, rows: newLoader(schema, []int{0, 1})}
		_, _, err := tbl.load(context.Background(), failExec{t}, batch, nil, false, false, &writeIntegrity{})
		want := `column "amt" is NOT NULL and cannot hold ` + v
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: load error = %v, want it to contain %q", v, err, want)
		}
		// Only the rows a load picks are checked.
		if err := tbl.rows.checkNotNull(batch.Rows(), []int{0}); err != nil {
			t.Fatalf("%s: finite row rejected: %v", v, err)
		}
		batch.Release()
	}
}

func TestSpecAdvertisesEncodedIntegrity(t *testing.T) {
	if !New().Spec().Capabilities.EncodedIntegrity {
		t.Fatal("MySQL sink must require encoded integrity evidence")
	}
}

func TestReverseTunnelHostAddsTheMethod(t *testing.T) {
	methods := func(connector *Sink) []string {
		var values []string
		for _, field := range connector.Spec().Config.Fields {
			if field.Name != dbconfig.TunnelField {
				continue
			}
			for _, option := range field.Fields[0].Enum {
				values = append(values, option.Value)
			}
		}
		return values
	}
	connector := New()
	if got := methods(connector); slices.Contains(got, dbconfig.TunnelReverse) || !slices.Contains(got, dbconfig.TunnelSSH) {
		t.Fatalf("methods without a host = %v", got)
	}
	connector.UseReverseTunnelHost("tunnel.internal")
	if got := methods(connector); !slices.Contains(got, dbconfig.TunnelReverse) {
		t.Fatalf("methods with a host = %v", got)
	}
}
