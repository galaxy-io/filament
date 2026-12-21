package mysql

import (
	"bytes"
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
)

type collect struct{ chunks []*arrowbatch.Batch }

func (c *collect) Chunk(ch *arrowbatch.Batch) error { c.chunks = append(c.chunks, ch); return nil }
func (c *collect) Drained(rowmodel.Meta, int) error { return nil }

// TestAppendBinlogRowEnumSet feeds enum and set values in the form go-mysql
// decodes them from a row event (the 1-based member index and the member
// bitmap, as int64) and expects the member text the query path reads.
func TestAppendBinlogRowEnumSet(t *testing.T) {
	dec := newRowDecoder("t", []column{
		{name: "size", dataType: "enum", fullType: "enum('small','Medium','it''s')"},
		{name: "tags", dataType: "set", fullType: "set('a','b','c')"},
		{name: "opts", dataType: "set", fullType: "set('','x')"},
	}, nil)
	rows := []struct {
		row              []any
		size, tags, opts string
	}{
		{[]any{int64(2), int64(5), int64(3)}, "Medium", "a,c", "x"}, // no comma after the empty member
		{[]any{int64(3), int64(0), int64(1)}, "it's", "", ""},
		{[]any{int64(0), int64(2), int64(2)}, "", "b", "x"}, // 0 is enum's '' error value
	}
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(dec.schema), nil, arrowbatch.Options{MaxRows: len(rows)}, c)
	for _, r := range rows {
		if err := dec.appendBinlogRow(b, r.row, nil); err != nil {
			t.Fatal(err)
		}
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
	}
	defer c.chunks[0].Release()
	size := c.chunks[0].Rows().Column(0).(*array.String)
	tags := c.chunks[0].Rows().Column(1).(*array.String)
	opts := c.chunks[0].Rows().Column(2).(*array.String)
	for i, r := range rows {
		if got := size.Value(i); got != r.size {
			t.Errorf("row %d size = %q, want %q", i, got, r.size)
		}
		if got := tags.Value(i); got != r.tags {
			t.Errorf("row %d tags = %q, want %q", i, got, r.tags)
		}
		if got := opts.Value(i); got != r.opts {
			t.Errorf("row %d opts = %q, want %q", i, got, r.opts)
		}
	}
}

// TestAppendBinlogRowBit feeds bit values as go-mysql decodes them (int64) and
// expects the big-endian bytes the query path reads for bit(M).
func TestAppendBinlogRowBit(t *testing.T) {
	dec := newRowDecoder("t", []column{
		{name: "flag", dataType: "bit", fullType: "bit(1)"},
		{name: "mask", dataType: "bit", fullType: "bit(12)"},
	}, nil)
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(dec.schema), nil, arrowbatch.Options{MaxRows: 1}, c)
	if err := dec.appendBinlogRow(b, []any{int64(1), int64(0x0a05)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	rows := c.chunks[0].Rows()
	if got := rows.Column(0).(*array.Binary).Value(0); string(got) != "\x01" {
		t.Errorf("flag = %x, want 01", got)
	}
	if got := rows.Column(1).(*array.Binary).Value(0); string(got) != "\x0a\x05" {
		t.Errorf("mask = %x, want 0a05", got)
	}
}

// TestAppendBinlogRowBinary feeds binary values as go-mysql decodes them from a
// row event (fixed-width bytes as []byte or string, trailing 0x00 omitted by
// the server) and expects the full declared width the query path reads.
func TestAppendBinlogRowBinary(t *testing.T) {
	dec := newRowDecoder("t", []column{
		{name: "id", dataType: "binary", fullType: "binary(16)"},
		{name: "full", dataType: "binary", fullType: "binary(16)"},
		{name: "fullzero", dataType: "binary", fullType: "binary(16)"},
		{name: "short", dataType: "binary", fullType: "binary(4)"},
		{name: "varbin", dataType: "varbinary", fullType: "varbinary(16)"},
		{name: "blob", dataType: "blob", fullType: "blob"},
		{name: "nowidth", dataType: "binary", fullType: "binary"},
	}, nil)
	// Snapshot value for id: X'019A3C107B11722283339444A555B600'. The binlog
	// carries it as the 15 bytes before the trailing 0x00, and go-mysql decodes
	// the fixed-width column as a string.
	const snapshotID = "\x01\x9a\x3c\x10\x7b\x11\x72\x22\x83\x33\x94\x44\xa5\x55\xb6\x00"
	const full = "\x01\x9a\x3c\x10\x7b\x11\x72\x22\x83\x33\x94\x44\xa5\x55\xb6\xff"
	const fullzero = "\x01\x9a\x3c\x10\x7b\x11\x72\x22\x83\x33\x94\x44\xa5\x55\xb6\x00"
	row := []any{
		snapshotID[:len(snapshotID)-1],
		[]byte(full),
		[]byte(fullzero),
		[]byte{0xde, 0xad},
		[]byte{0x01, 0x00},
		[]byte{0x0a, 0x00},
		"abc",
	}
	want := [][]byte{
		[]byte(snapshotID),
		[]byte(full),
		[]byte(fullzero),
		{0xde, 0xad, 0x00, 0x00},
		{0x01, 0x00},
		{0x0a, 0x00},
		[]byte("abc"),
	}
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(dec.schema), nil, arrowbatch.Options{MaxRows: 1}, c)
	if err := dec.appendBinlogRow(b, row, nil); err != nil {
		t.Fatal(err)
	}
	if err := b.EndRow(rowmodel.Meta{}); err != nil {
		t.Fatal(err)
	}
	defer c.chunks[0].Release()
	rows := c.chunks[0].Rows()
	for i, name := range []string{"id", "full", "fullzero", "short", "varbin", "blob", "nowidth"} {
		got := rows.Column(i).(*array.Binary).Value(0)
		if !bytes.Equal(got, want[i]) {
			t.Errorf("%s = %x, want %x", name, got, want[i])
		}
	}
}

// TestAppendBinlogRowBinaryUsesTableMapWidth covers a replay after an ALTER
// widened a BINARY key: the row event's table map carries the width the row was
// written with, which wins over the widened catalog declaration. A map that
// names the column elsewhere resolves it by name; a non-fixed-string column
// (e.g. varbinary before an ALTER) stays raw.
func TestAppendBinlogRowBinaryUsesTableMapWidth(t *testing.T) {
	decode := func(t *testing.T, cols []column, row []any, tableMap *replication.TableMapEvent) []byte {
		t.Helper()
		dec := newRowDecoder("t", cols, nil)
		c := &collect{}
		b := arrowbatch.NewBuilder(arrowbatch.Schema(dec.schema), nil, arrowbatch.Options{MaxRows: 1}, c)
		if err := dec.appendBinlogRow(b, row, tableMap); err != nil {
			t.Fatal(err)
		}
		if err := b.EndRow(rowmodel.Meta{}); err != nil {
			t.Fatal(err)
		}
		defer c.chunks[0].Release()
		return c.chunks[0].Rows().Column(0).(*array.Binary).Value(0)
	}
	// The current catalog says binary(16), but the row was logged under
	// binary(4) before the ALTER: its map metadata says width 4.
	widened := []column{{name: "id", dataType: "binary", fullType: "binary(16)"}}
	if got, want := decode(t, widened, []any{[]byte{1, 2, 3}},
		&replication.TableMapEvent{ColumnType: []byte{gomysql.MYSQL_TYPE_STRING}, ColumnMeta: []uint16{0xfe04}}),
		[]byte{1, 2, 3, 0}; !bytes.Equal(got, want) {
		t.Errorf("widened binary(16) with binary(4) event map = %x, want %x", got, want)
	}
	// With column names in the map (binlog_row_metadata=FULL), the column is
	// found by name even when the event's columns are elsewhere or in another order.
	otherFirst := &replication.TableMapEvent{
		ColumnType: []byte{gomysql.MYSQL_TYPE_LONG, gomysql.MYSQL_TYPE_STRING},
		ColumnMeta: []uint16{0, 0xfe04},
		ColumnName: [][]byte{[]byte("other"), []byte("id")},
	}
	if got, want := decode(t, widened, []any{[]byte{1, 2, 3}}, otherFirst), []byte{1, 2, 3, 0}; !bytes.Equal(got, want) {
		t.Errorf("named binary(4) event map = %x, want %x", got, want)
	}
	// The column was varbinary(16) when this row was logged; the widened
	// catalog says binary(16), but the event's type says not fixed-width.
	notFixed := &replication.TableMapEvent{
		ColumnType: []byte{gomysql.MYSQL_TYPE_VAR_STRING},
		ColumnMeta: []uint16{16},
	}
	if got, want := decode(t, widened, []any{[]byte{1, 2, 3}}, notFixed), []byte{1, 2, 3}; !bytes.Equal(got, want) {
		t.Errorf("varbinary event map under binary(16) catalog = %x, want %x", got, want)
	}
	// An enum/set encoded as MYSQL_TYPE_STRING is not a fixed binary width.
	enumOld := &replication.TableMapEvent{
		ColumnType: []byte{gomysql.MYSQL_TYPE_STRING},
		ColumnMeta: []uint16{uint16(gomysql.MYSQL_TYPE_ENUM)<<8 | 1},
	}
	if got, want := decode(t, widened, []any{[]byte{1}}, enumOld), []byte{1}; !bytes.Equal(got, want) {
		t.Errorf("enum event map under binary(16) catalog = %x, want %x", got, want)
	}
}

func TestTableMapStringLength(t *testing.T) {
	for meta, want := range map[uint16]int{
		0xfe04: 4,  // binary(4) / char width from MySQL 8.4
		0xfe10: 16, // binary(16)
		0xfe01: 1,  // binary(1)
		4:      4,
	} {
		if got := tableMapStringLength(meta); got != want {
			t.Errorf("tableMapStringLength(%#x) = %d, want %d", meta, got, want)
		}
	}
}

func TestStatementKinds(t *testing.T) {
	for query, want := range map[string]xaKind{
		"XA START X'31',X'',1":            xaOpen,
		"xa begin 'a'":                    xaOpen,
		"XA END X'31',X'',1":              xaInside,
		"XA COMMIT X'31',X'',1 ONE PHASE": xaOnePhase,
		"XA COMMIT X'31',X'',1":           xaOutcome,
		"XA ROLLBACK X'31',X'',1":         xaOutcome,
		"COMMIT":                          xaNone,
		"ALTER TABLE xa ADD c int":        xaNone,
	} {
		if got := xaKindOf(query); got != want {
			t.Errorf("xaKindOf(%q) = %v, want %v", query, got, want)
		}
	}
	for _, c := range []struct {
		query, schema string
		want          []rowless
	}{
		{"TRUNCATE TABLE orders", "app", []rowless{{"app", "orders", false}}},
		{"truncate `orders`", "app", []rowless{{"app", "orders", false}}},
		{"TRUNCATE app.orders", "admin", []rowless{{"app", "orders", false}}},
		{"/* note */ TRUNCATE TABLE `app`.`order items`", "", []rowless{{"app", "order items", false}}},
		{"ALTER TABLE orders DROP PARTITION p2023", "app", []rowless{{"app", "orders", true}}},
		{"alter table `app`.`orders` truncate partition p1, p2", "admin", []rowless{{"app", "orders", true}}},
		{"ALTER TABLE orders TRUNCATE PARTITION ALL", "app", []rowless{{"app", "orders", true}}},
		{"ALTER TABLE orders DISCARD PARTITION p1 TABLESPACE", "app", []rowless{{"app", "orders", true}}},
		{"ALTER TABLE orders IMPORT PARTITION p1 TABLESPACE", "app", []rowless{{"app", "orders", true}}},
		{"ALTER TABLE orders EXCHANGE PARTITION p1 WITH TABLE archive.orders_old", "app", []rowless{{"app", "orders", true}, {"archive", "orders_old", true}}},
		{"ALTER TABLE orders EXCHANGE PARTITION p1 WITH TABLE `staging` WITHOUT VALIDATION", "app", []rowless{{"app", "orders", true}, {"app", "staging", true}}},
		{"TRUNCATE TABLE `app` . `a``b`", "", []rowless{{"app", "a`b", false}}},
		{"ALTER TABLE orders DROP /* maintenance */ PARTITION p0", "app", []rowless{{"app", "orders", true}}},
		{"ALTER TABLE orders COMMENT = 'DROP PARTITION p1'", "app", nil},
		// Statements that keep the rows, or name a column like a partition.
		{"DELETE FROM orders", "app", nil},
		{"ALTER TABLE orders REORGANIZE PARTITION p1 INTO (PARTITION p1a VALUES LESS THAN (10), PARTITION p1b VALUES LESS THAN (20))", "app", nil},
		{"ALTER TABLE orders ADD PARTITION (PARTITION p9 VALUES LESS THAN (90))", "app", nil},
		{"ALTER TABLE orders DROP COLUMN partition_key", "app", nil},
		{"ALTER TABLE orders DROP `partition`", "app", nil},
		{"ALTER TABLE orders REMOVE PARTITIONING", "app", nil},
	} {
		if got := rowlessTables(statementTokens(c.query), c.schema); !slices.Equal(got, c.want) {
			t.Errorf("rowlessTables(%q) = %v, want %v", c.query, got, c.want)
		}
	}
}

// A statement that only marks a transaction keeps the cached column lists,
// and any other may be DDL and drops them.
func TestStatementKeepsDecodersAcrossTransactions(t *testing.T) {
	s := &Source{database: "app"}
	r := &cdcRun{tracked: map[string]bool{"orders": true}, tables: map[string]*cdcTable{"orders": {dec: &rowDecoder{}}}}
	for _, q := range []string{"BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT a", "ROLLBACK TO a"} {
		if err := r.statement(t.Context(), s, &replication.QueryEvent{Query: []byte(q), Schema: []byte("app")}); err != nil {
			t.Fatal(err)
		}
		if r.tables["orders"].dec == nil {
			t.Fatalf("%s dropped the cached decoder", q)
		}
	}
	if err := r.statement(t.Context(), s, &replication.QueryEvent{Query: []byte("ALTER TABLE orders ADD c int"), Schema: []byte("app")}); err != nil {
		t.Fatal(err)
	}
	if r.tables["orders"].dec != nil {
		t.Fatal("DDL kept the cached decoder")
	}
}
