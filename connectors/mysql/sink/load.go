package mysql

// LOAD DATA payload framing. A batch's Arrow columns are rendered as
// tab-separated lines and streamed to the server through the driver's
// LOAD DATA LOCAL INFILE reader handler.

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament/rowmodel"
)

// loader renders rows of one Arrow schema as a LOAD DATA payload for a subset of
// the destination table's columns.
type loader struct {
	cols []loadCol
	// notNull are the Arrow columns of NOT NULL unbounded decimals, which
	// checkBatch scans before a write.
	notNull []int
}

type loadCol struct {
	idx  int
	text valueFn
}

var loadCRCTable = crc32.MakeTable(crc32.Castagnoli)

// newLoader prepares renderers for the Arrow columns idx of schema.
func newLoader(schema *arrow.Schema, idx []int) *loader {
	l := &loader{cols: make([]loadCol, len(idx))}
	for n, i := range idx {
		f := schema.Field(i)
		l.cols[n] = loadCol{idx: i, text: textFor(f)}
		if !f.Nullable && decimalText(f) {
			l.notNull = append(l.notNull, i)
		}
	}
	return l
}

// checkNotNull fails when a row other than a delete holds NaN or an infinity
// in a NOT NULL unbounded decimal column. MySQL has no decimal form for these
// and the column cannot take the null they land as, so the batch fails here,
// naming the column, rather than on the server's warning. Every such row
// counts, also one a later change to its key supersedes: applying the rows in
// order would fail on it, and the merge folds text keys on the server, where
// Go cannot tell which rows are superseded. A delete writes no values.
func (l *loader) checkNotNull(rows arrow.RecordBatch, op func(int) rowmodel.Operation) error {
	for _, c := range l.notNull {
		col, ok := rows.Column(c).(*array.String)
		if !ok {
			continue
		}
		for i := range col.Len() {
			if col.IsNull(i) || !nonFinite(col.Value(i)) || op(i) == rowmodel.OpDelete {
				continue
			}
			return fmt.Errorf("column %q is NOT NULL and cannot hold %s, which has no MySQL decimal form", rows.Schema().Field(c).Name, col.Value(i))
		}
	}
	return nil
}

// encode renders the rows sel picks, in its order, or every row when sel is
// nil, as one payload. ops, when set, appends each row's position in the batch
// and its operation, the merge stage's bookkeeping columns.
func (l *loader) encode(rows arrow.RecordBatch, sel []int, ops func(int) rowmodel.Operation) ([]byte, uint32) {
	n := int(rows.NumRows())
	if sel != nil {
		n = len(sel)
	}
	dst := make([]byte, 0, n*8*(len(l.cols)+2))
	cols := rows.Columns()
	if sel == nil {
		for i := range n {
			dst = l.appendRow(dst, cols, i, ops)
		}
	} else {
		for _, i := range sel {
			dst = l.appendRow(dst, cols, i, ops)
		}
	}
	return dst, crc32.Checksum(dst, loadCRCTable)
}

// appendRow renders row i as one tab-separated line.
func (l *loader) appendRow(dst []byte, cols []arrow.Array, i int, ops func(int) rowmodel.Operation) []byte {
	for n, lc := range l.cols {
		if n > 0 {
			dst = append(dst, '\t')
		}
		col := cols[lc.idx]
		if col.IsNull(i) {
			dst = append(dst, '\\', 'N')
			continue
		}
		dst = lc.text(dst, col, i)
	}
	if ops != nil {
		dst = append(dst, '\t')
		dst = strconv.AppendInt(dst, int64(i), 10)
		dst = append(dst, '\t')
		dst = strconv.AppendInt(dst, int64(ops(i)), 10)
	}
	return append(dst, '\n')
}

// verifyLoadChecksum rechecks the exact LOAD DATA payload immediately before
// the transport write.
func verifyLoadChecksum(payload []byte, expected uint32) error {
	actual := crc32.Checksum(payload, loadCRCTable)
	if actual != expected {
		return fmt.Errorf("LOAD DATA serialization CRC divergence: encoded %08x, expected %08x", actual, expected)
	}
	return nil
}

// readerSeq numbers the payload readers, whose handler names are process-global.
var readerSeq atomic.Uint64

// register hands a payload to the driver under a fresh handler name and returns
// the name (for "Reader::<name>") and the deregistration to defer.
func register(payload []byte) (name string, done func()) {
	name = "filament-" + strconv.FormatUint(readerSeq.Add(1), 10)
	mysql.RegisterReaderHandler(name, func() io.Reader { return bytes.NewReader(payload) })
	return name, func() { mysql.DeregisterReaderHandler(name) }
}

// loadSQL builds the LOAD DATA statement for a payload: local reader, binary
// character set (bytes pass through as rendered), tab/newline framing, backslash
// escapes. replace makes duplicate keys overwrite (the upsert idiom). A JSON
// column cannot take a binary string, so json marks the columns that load
// through a variable converted to utf8mb4.
func loadSQL(reader, qualified string, idents []string, json []bool, replace bool) string {
	var b strings.Builder
	b.WriteString("LOAD DATA LOCAL INFILE 'Reader::")
	b.WriteString(reader)
	b.WriteString("' ")
	if replace {
		b.WriteString("REPLACE ")
	}
	b.WriteString("INTO TABLE ")
	b.WriteString(qualified)
	b.WriteString(" CHARACTER SET binary FIELDS TERMINATED BY '\\t' ESCAPED BY '\\\\' LINES TERMINATED BY '\\n' (")
	var sets []string
	for i, ident := range idents {
		if i > 0 {
			b.WriteString(", ")
		}
		if i < len(json) && json[i] {
			v := "@filament_" + strconv.Itoa(i)
			b.WriteString(v)
			sets = append(sets, ident+" = CONVERT("+v+" USING utf8mb4)")
			continue
		}
		b.WriteString(ident)
	}
	b.WriteString(")")
	if len(sets) > 0 {
		b.WriteString(" SET ")
		b.WriteString(strings.Join(sets, ", "))
	}
	return b.String()
}
