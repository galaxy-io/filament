package mysql

import (
	"slices"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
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
	dec := newRowDecoder(flavorMySQL, "t", []column{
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
		if err := dec.appendBinlogRow(b, r.row); err != nil {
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
	dec := newRowDecoder(flavorMySQL, "t", []column{
		{name: "flag", dataType: "bit", fullType: "bit(1)"},
		{name: "mask", dataType: "bit", fullType: "bit(12)"},
	}, nil)
	c := &collect{}
	b := arrowbatch.NewBuilder(arrowbatch.Schema(dec.schema), nil, arrowbatch.Options{MaxRows: 1}, c)
	if err := dec.appendBinlogRow(b, []any{int64(1), int64(0x0a05)}); err != nil {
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
		{"TRUNCATE TABLE orders", "app", []rowless{{"app", "orders", false, false, false, false, false}}},
		{"truncate `orders`", "app", []rowless{{"app", "orders", false, false, false, false, false}}},
		{"TRUNCATE app.orders", "admin", []rowless{{"app", "orders", false, false, false, false, false}}},
		{"/* note */ TRUNCATE TABLE `app`.`order items`", "", []rowless{{"app", "order items", false, false, false, false, false}}},
		{"ALTER TABLE orders DROP PARTITION p2023", "app", []rowless{{"app", "orders", true, false, false, false, false}}},
		{"alter table `app`.`orders` truncate partition p1, p2", "admin", []rowless{{"app", "orders", true, false, false, false, false}}},
		{"ALTER TABLE orders TRUNCATE PARTITION ALL", "app", []rowless{{"app", "orders", true, false, false, false, false}}},
		{"ALTER TABLE orders DISCARD PARTITION p1 TABLESPACE", "app", []rowless{{"app", "orders", true, false, false, false, false}}},
		{"ALTER TABLE orders IMPORT PARTITION p1 TABLESPACE", "app", []rowless{{"app", "orders", true, false, false, false, false}}},
		{"ALTER TABLE orders EXCHANGE PARTITION p1 WITH TABLE archive.orders_old", "app", []rowless{{"app", "orders", true, false, false, false, false}, {"archive", "orders_old", true, false, false, false, false}}},
		{"ALTER TABLE orders EXCHANGE PARTITION p1 WITH TABLE `staging` WITHOUT VALIDATION", "app", []rowless{{"app", "orders", true, false, false, false, false}, {"app", "staging", true, false, false, false, false}}},
		{"TRUNCATE TABLE `app` . `a``b`", "", []rowless{{"app", "a`b", false, false, false, false, false}}},
		{"ALTER TABLE orders DROP /* maintenance */ PARTITION p0", "app", []rowless{{"app", "orders", true, false, false, false, false}}},
		{"ALTER TABLE orders COMMENT = 'DROP PARTITION p1'", "app", nil},
		// Statements that keep the rows, or name a column like a partition.
		{"DELETE FROM orders", "app", nil},
		{"ALTER TABLE orders REORGANIZE PARTITION p1 INTO (PARTITION p1a VALUES LESS THAN (10), PARTITION p1b VALUES LESS THAN (20))", "app", nil},
		{"ALTER TABLE orders ADD PARTITION (PARTITION p9 VALUES LESS THAN (90))", "app", nil},
		{"DROP TABLE orders", "app", []rowless{{"app", "orders", false, false, true, false, false}}},
		{"DROP TABLE IF EXISTS `app`.`orders`,`order items` /* generated by server */", "admin", []rowless{{"app", "orders", false, false, true, false, false}, {"admin", "order items", false, false, true, false, false}}},
		{"DROP DATABASE IF EXISTS app", "app", []rowless{{"app", "", false, false, true, true, false}}},
		{"DROP TEMPORARY TABLE IF EXISTS orders", "app", nil},
		{"DROP /*!40005 TEMPORARY */ TABLE orders", "app", nil},
		{"DROP VIEW orders", "app", nil},
		{"DROP INDEX i ON orders", "app", nil},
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
		if err := r.statement(s, &replication.QueryEvent{Query: []byte(q), Schema: []byte("app")}); err != nil {
			t.Fatal(err)
		}
		if r.tables["orders"].dec == nil {
			t.Fatalf("%s dropped the cached decoder", q)
		}
	}
	if err := r.statement(s, &replication.QueryEvent{Query: []byte("ALTER TABLE orders ADD c int"), Schema: []byte("app")}); err != nil {
		t.Fatal(err)
	}
	if r.tables["orders"].dec != nil {
		t.Fatal("DDL kept the cached decoder")
	}
}

func TestCheckStatementFormat(t *testing.T) {
	for _, query := range []string{"INSERT INTO orders VALUES (1)", "SELECT `app`.`add_order`()"} {
		if err := flavorMySQL.checkStatementFormat(statementTokens(query)); err == nil {
			t.Errorf("%q was read past", query)
		}
	}
	for _, query := range []string{"BEGIN", "CREATE TABLE copy AS SELECT * FROM orders", "ALTER TABLE orders ADD note text"} {
		if err := flavorMySQL.checkStatementFormat(statementTokens(query)); err != nil {
			t.Errorf("%q: %v", query, err)
		}
	}
}
