package sqlserver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	mssql "github.com/microsoft/go-mssqldb"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

// A continuous stream reads each table's baseline in windows of primary-key
// ranges, one table at a time, between polls of the change tables. Every
// window is its own epoch, so a baseline survives worker restarts window by
// window, and no read outlives a window.
//
// Each row has one owner, the window or the change tables, so a destination
// gets it once. That is the DBLog watermark rule. The epoch that lands a
// window plans the next one's range, and from its position on the session
// delivers every change to a key up to the end of that range, and records the
// keys it changes. Changes to keys past it are dropped, because a later window
// reads them. A window reads its range after every change the session
// delivered, and holds its rows until the session has read the change tables
// as far as the log ended once the read was done: every commit the read could
// see is before that. It then lands the rows of the keys no change reached
// since its range was planned. The destination holds nothing of them, so they
// land under a KnownNewKeys control.
//
// Change tables trail the log by the capture job, so the session cannot read
// them to the log end until capture has. It gets there once capture writes a
// later commit, or once a capture scan that began after the log end was read
// finds nothing to capture.
//
// The range and the position it was planned at are certified, so a session
// that resumes a window reads the change tables again from that position, to
// learn which keys changed, and delivers nothing it reads before the certified
// position. A replay of a window thus covers the same range, carries the same
// landing name, and lands a subset of the same rows, as the contract for
// KnownNewKeys requires.
//
// Comparing a change's key to a window's range happens in Go, which knows the
// order of integers and of uniqueidentifiers but not of a collation or of
// binary values, which SQL Server pads to compare. A table whose key is
// anything else reads windows that merge every row, at the stream's position.
// The change tables then apply every change from the first window on. A row a
// window sees can repeat a change delivered after it. Merging makes that
// harmless, but a destination that appends every change keeps both. A
// destination that cannot be emptied takes merged windows too, and the
// deletes that precede its first window.

// defaultWindowMiB is how many MiB of rows a held window plans to read unless
// window_mib says otherwise. A window still reads minHeldRows rows, however
// wide. It holds every row of its range, rows loaded since it was planned too,
// so that a window read again after a restart lands under the same name.
const defaultWindowMiB = 64

// windowBytes is how many bytes of rows a held window plans to read.
func (s *Source) windowBytes() int64 {
	return int64(cmp.Or(s.windowMiB, defaultWindowMiB)) << 20
}

// minHeldRows is the fewest rows a held window plans to read.
const minHeldRows = 100

// heldRowBytes is what a held column costs beyond its value.
const heldRowBytes = 24

// baselineAnchor is where a table's baseline starts, the cursor's opaque
// anchor.
type baselineAnchor struct {
	// ID tells this anchor from every other, for the landing names.
	ID    string   `json:"id"`
	Keys  []string `json:"keys"`
	Types []string `json:"types"`
	// Collations are the key columns' collations, empty for a column without
	// one. Windows page in their order.
	Collations []string `json:"collations,omitempty"`
	// Merge says windows merge their rows and the change tables apply every
	// change.
	Merge bool `json:"merge,omitempty"`
}

// baselineProgress is the cursor's opaque token. Next is the last key landed,
// empty before the first window. Hi is the last key of the next window, empty
// when it runs to the end of the table, and Since the LSN it was planned at.
// Merged windows have no planned range.
type baselineProgress struct {
	Next  []string `json:"next,omitempty"`
	Hi    []string `json:"hi,omitempty"`
	Since string   `json:"since,omitempty"`
}

// baselineCursor is the decoded streamkit.BaselineCursor of one table.
type baselineCursor struct {
	Generation int
	Seq        int
	baselineAnchor
	baselineProgress
	Done bool
}

func (c baselineCursor) generic() (streamkit.BaselineCursor, error) {
	g := streamkit.BaselineCursor{Generation: c.Generation, Seq: c.Seq, Done: c.Done}
	err := g.Encode(c.baselineAnchor, c.baselineProgress)
	return g, err
}

func cursorFrom(g streamkit.BaselineCursor) (baselineCursor, error) {
	c := baselineCursor{Generation: g.Generation, Seq: g.Seq, Done: g.Done}
	if err := g.Decode(&c.baselineAnchor, &c.baselineProgress); err != nil {
		return c, fmt.Errorf("sqlserver: baseline cursor: %w", err)
	}
	if c.ID == "" || len(c.Keys) == 0 || len(c.Keys) != len(c.Types) || g.Owed {
		return c, errors.New("sqlserver: baseline cursor out of range")
	}
	for _, key := range [][]string{c.Next, c.Hi} {
		if len(key) != 0 && len(key) != len(c.Keys) {
			return c, errors.New("sqlserver: baseline cursor key out of range")
		}
	}
	if c.Merge != (c.Since == "") {
		return c, errors.New("sqlserver: baseline cursor out of range")
	}
	if c.Since != "" {
		if _, err := parseLSN(c.Since); err != nil {
			return c, fmt.Errorf("sqlserver: baseline cursor since: %w", err)
		}
	}
	return c, nil
}

// keyKind is how a key column orders, when Go can tell.
type keyKind uint8

const (
	keySigned keyKind = iota + 1
	keyGUID
)

// guidOrder is the order SQL Server compares a uniqueidentifier's stored
// bytes in: the last six first, the first four last.
var guidOrder = [16]int{10, 11, 12, 13, 14, 15, 8, 9, 6, 7, 4, 5, 0, 1, 2, 3}

// orderKey encodes a key, as checkpoint text, so that bytes.Compare orders it
// as SQL Server does. Integers are fixed width and big-endian with the sign
// flipped. A uniqueidentifier's stored bytes are laid out in the order SQL
// Server compares them.
func orderKey(kinds []keyKind, values []string) ([]byte, error) {
	if len(values) != len(kinds) {
		return nil, fmt.Errorf("key has %d values for %d columns", len(values), len(kinds))
	}
	var out []byte
	for i, kind := range kinds {
		switch kind {
		case keySigned:
			n, err := strconv.ParseInt(values[i], 10, 64)
			if err != nil {
				return nil, err
			}
			out = binary.BigEndian.AppendUint64(out, uint64(n)^1<<63) //nolint:gosec // the sign flip is the point
		case keyGUID:
			stored, err := guidBytes(values[i])
			if err != nil {
				return nil, err
			}
			for _, at := range guidOrder {
				out = append(out, stored[at])
			}
		}
	}
	return out, nil
}

// guidBytes reads a uniqueidentifier as SQL Server displays it into the bytes
// it stores: the first three groups little-endian, the rest as written.
func guidBytes(text string) ([16]byte, error) {
	var stored [16]byte
	raw, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
	if err != nil || len(raw) != 16 || len(text) != 36 {
		return stored, fmt.Errorf("uniqueidentifier %q", text)
	}
	stored[0], stored[1], stored[2], stored[3] = raw[3], raw[2], raw[1], raw[0]
	stored[4], stored[5] = raw[5], raw[4]
	stored[6], stored[7] = raw[7], raw[6]
	copy(stored[8:], raw[8:])
	return stored, nil
}

// keyKinds returns how each key column orders, or nil when Go cannot order
// one of them as SQL Server does.
func keyKinds(pks []column) []keyKind {
	kinds := make([]keyKind, len(pks))
	for i, c := range pks {
		switch {
		case isIntType(c.typeName):
			kinds[i] = keySigned
		case c.typeName == "uniqueidentifier":
			kinds[i] = keyGUID
		default:
			return nil
		}
	}
	return kinds
}

// baselineTable is a table whose baseline the session reads, and how its
// changes are owned meanwhile.
type baselineTable struct {
	ct   *cdcTable
	name string
	keys []keyColumn
	// kinds orders the key in Go. Nil means windows merge.
	kinds   []keyKind
	retains bool
	// cursor is nil until the baseline is anchored.
	cursor *baselineCursor
	// next is the order key of the last key landed, nil before any, and hi
	// the next window's last, nil to the end.
	next, hi []byte
	// since is where changed records the keys up to hi that a change reached.
	since   lsn
	changed map[string]bool
	held    *heldWindow
	// rowBytes is how many bytes a held row takes, as the last window held
	// them, or as the server estimates before any. Zero is unknown.
	rowBytes int64
	// types and collations are the key's when the baseline was planned.
	types, collations []string
	// floor is the position an anchor must be at or after: the newest
	// capture instance holds every change after it.
	floor lsn
}

// plan sets the range the change tables own up to, from since on.
func (t *baselineTable) plan(c baselineCursor) error {
	var err error
	if t.next, err = t.cursorKey(c.Next); err != nil {
		return err
	}
	if t.hi, err = t.cursorKey(c.Hi); err != nil {
		return err
	}
	t.changed, t.held = map[string]bool{}, nil
	if c.Merge {
		return nil
	}
	t.since, err = parseLSN(c.Since)
	return err
}

// cursorKey is the order key of a cursor's key, nil for none.
func (t *baselineTable) cursorKey(key []string) ([]byte, error) {
	if len(key) == 0 || t.kinds == nil {
		return nil, nil
	}
	k, err := orderKey(t.kinds, key)
	if err != nil {
		return nil, fmt.Errorf("sqlserver: baseline cursor key: %w", err)
	}
	return k, nil
}

// owns decides what a change to the table in transaction txn becomes, and
// records a key of the planned window that it changes. A transaction read
// again only records.
func (t *baselineTable) owns(op rowmodel.Operation, key []string, txn lsn, replaying bool) (changeFate, error) {
	switch {
	case t.cursor == nil && !replaying && op == rowmodel.OpDelete && t.retains:
		return changeKeyOnly, nil
	case t.cursor == nil:
		return changeDropped, nil
	case t.kinds == nil && replaying:
		return changeDropped, nil
	case t.kinds == nil:
		return changeKept, nil
	}
	if key == nil {
		return changeDropped, fmt.Errorf("sqlserver continuous: a change to %s holds its key in another type than the table has; resync the table", t.ct.t.qualified)
	}
	k, err := orderKey(t.kinds, key)
	if err != nil {
		return changeDropped, fmt.Errorf("sqlserver continuous: key of %s: %w", t.name, err)
	}
	if t.hi != nil && bytes.Compare(k, t.hi) > 0 {
		return changeDropped, nil
	}
	if (t.next == nil || bytes.Compare(k, t.next) > 0) && txn.compare(t.since) > 0 {
		t.changed[string(k)] = true
	}
	if replaying {
		return changeDropped, nil
	}
	return changeKept, nil
}

// heldWindow is a window's rows and their order keys, kept until the session
// reads every change its read could see.
type heldWindow struct {
	rows []*bufferedChange
	keys []string
	decs []decodeFunc
	// bytes is what the rows take.
	bytes int64
	// end is where the log ended once the read was done: every commit the read
	// saw is at or before it.
	end lsn
}

// baselineWork is the tables whose baselines the session reads. A table leaves
// once its baseline is done, and the change tables apply all of its changes.
type baselineWork struct {
	tables map[string]*baselineTable
}

func (b *baselineWork) table(name string) *baselineTable {
	if b == nil {
		return nil
	}
	return b.tables[name]
}

// unanchored reports a table whose baseline has no anchor yet.
func (b *baselineWork) unanchored(name string) bool {
	t := b.table(name)
	return t != nil && t.cursor == nil
}

// since lists the positions the session's pending windows record changes from.
func (b *baselineWork) since() []lsn {
	if b == nil {
		return nil
	}
	var at []lsn
	for _, t := range b.tables {
		if t.cursor != nil && !t.cursor.Merge {
			at = append(at, t.since)
		}
	}
	return at
}

// planBaselines chooses the tables the session reads baselines for. A cursor
// whose key no longer matches the table, or that merges where the table no
// longer does or the reverse, is left for a new anchor.
func (s *Source) planBaselines(opts filament.StreamOpenOpts, cursors map[string]streamkit.BaselineCursor, fresh bool, run *cdcRun) (*baselineWork, []streamkit.BaselineTable, error) {
	if s.snapshotMode != filament.SnapshotInitial {
		return nil, nil, nil
	}
	planned := streamkit.PlanBaselines(opts, cursors, fresh)
	if len(planned) == 0 {
		return nil, nil, nil
	}
	work := &baselineWork{tables: map[string]*baselineTable{}}
	for i, p := range planned {
		ct := run.byName[p.Name]
		t := &baselineTable{ct: ct, name: p.Name, retains: opts.Retains[p.Name], floor: instanceFloor(ct)}
		for _, c := range ct.t.pks {
			t.keys = append(t.keys, keyColumn{name: c.name, decl: c.decl()})
			t.types, t.collations = append(t.types, c.decl()), append(t.collations, c.collation)
		}
		if !t.retains {
			t.kinds = keyKinds(ct.t.pks)
		}
		if t.kinds == nil && opts.Appends[p.Name] {
			return nil, nil, fmt.Errorf("sqlserver continuous: %s has a primary key Go cannot order as SQL Server does, so its baseline merges rows the change tables may send again, which a destination that appends every change would keep twice; "+
				"give the table an integer or uniqueidentifier key, or write it to a destination that merges", p.Name)
		}
		work.tables[p.Name] = t
		if p.Cursor == nil {
			continue
		}
		c, err := cursorFrom(*p.Cursor)
		if err != nil {
			return nil, nil, err
		}
		if !slices.Equal(c.Keys, keyNames(t.keys)) || !slices.Equal(c.Types, t.types) || !slices.Equal(c.Collations, t.collations) || c.Merge != (t.kinds == nil) {
			planned[i].Cursor = nil
			continue
		}
		if err := t.plan(c); err != nil {
			return nil, nil, err
		}
		t.cursor = &c
	}
	return work, planned, nil
}

func keyNames(keys []keyColumn) []string {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = k.name
	}
	return names
}

// windowRows is how many rows a window plans to read.
func (s *Source) windowRows() int64 {
	if s.shardRows > 0 {
		return s.shardRows
	}
	return defaultShardRows
}

// heldRows is how many rows t's next held window plans to read: a window's
// rows, fewer when they would take more than windowBytes.
func (s *Source) heldRows(t *baselineTable) int64 {
	rows := s.windowRows()
	if t.rowBytes <= 0 {
		return rows
	}
	return min(rows, max(s.windowBytes()/t.rowBytes, minHeldRows))
}

// estimateRowBytes reads the server's count of t's pages and rows, which a
// held row of it takes about as much as. A table with no rows gets none.
func (s *Source) estimateRowBytes(ctx context.Context, t *baselineTable) error {
	var size *int64
	err := s.db.QueryRowContext(ctx, `SELECT SUM(used_page_count) * 8192 / NULLIF(SUM(row_count), 0)
FROM sys.dm_db_partition_stats WHERE object_id = OBJECT_ID(@p1) AND index_id IN (0, 1)`, t.ct.t.qualified).Scan(&size)
	if isPermissionError(err) {
		// Without the grant the first window reads the fewest rows, and the
		// next ones are sized by the rows it held.
		t.rowBytes = s.windowBytes() / minHeldRows
		return nil
	}
	if err != nil {
		return fmt.Errorf("estimate row size: %w", err)
	}
	if size != nil {
		t.rowBytes = *size + int64(heldRowBytes*len(t.ct.t.schema.Fields))
	}
	return nil
}

// Ready reads a window of a table whose keys Go orders, and holds it until the
// session has read every change its read could see. A table waits to be
// anchored until the session has read past where its newest capture instance
// began.
func (s *cdcSession) Ready(ctx context.Context, table string) (bool, error) {
	t := s.baseline.table(table)
	switch {
	case t == nil:
		return true, nil
	case t.cursor == nil:
		return s.await(t.floor), nil
	case t.kinds == nil:
		return true, nil
	}
	if t.held == nil {
		if err := s.holdWindow(ctx, t); err != nil {
			return false, err
		}
	}
	// A restarted session reads again the changes from the window's plan on,
	// and the window waits for them as well as for its end.
	return s.await(t.held.end), nil
}

// Awaiting names the position the current window of table waits for the
// session to read to.
func (s *cdcSession) Awaiting(table string) (filament.Position, bool) {
	t := s.baseline.table(table)
	switch {
	case t == nil:
		return filament.Position{}, false
	case t.cursor == nil && s.position.compare(t.floor) < 0:
		return lsnPosition(t.floor), true
	case t.held != nil && s.position.compare(t.held.end) < 0:
		return lsnPosition(t.held.end), true
	}
	return filament.Position{}, false
}

// holdWindow reads t's planned range, then the log end, which every commit
// the read saw is before.
func (s *cdcSession) holdWindow(ctx context.Context, t *baselineTable) error {
	c := t.cursor
	h := &heldWindow{}
	where, args := rangeWhere(t.keys, c.Next, c.Hi)
	query := fmt.Sprintf("SELECT %s FROM %s t%s ORDER BY %s OPTION (MAXDOP 1)", t.ct.t.selectList, t.ct.t.qualified, where, keyOrder(t.keys, ""))
	err := s.source.inReadTx(ctx, func(ctx context.Context, q querier) error {
		rows, err := q.QueryContext(ctx, query, append(args, mssql.RawRows{Handler: &heldReader{t: t, h: h}})...)
		if err != nil {
			return err
		}
		for rows.Next() { //nolint:revive // rows are delivered to the handler
		}
		return errors.Join(rows.Err(), rows.Close())
	})
	if err != nil {
		return fmt.Errorf("sqlserver continuous: baseline %s: %w", t.name, err)
	}
	end, _, ok, err := s.source.logEnd(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("sqlserver continuous: baseline %s: the log end is no longer reported", t.name)
	}
	h.end = end
	t.held = h
	return nil
}

// heldReader keeps a window's rows as the server sent them, with their keys.
type heldReader struct {
	t       *baselineTable
	h       *heldWindow
	keyCols []int
	fmts    []keyFormatter
	text    []string
}

func (r *heldReader) Columns(cols []mssql.RawColumn) error {
	fields := r.t.ct.t.schema.Fields
	if len(cols) != len(fields) {
		return fmt.Errorf("window read returned %d columns, the schema has %d", len(cols), len(fields))
	}
	r.h.decs = make([]decodeFunc, len(fields))
	for i := range fields {
		dec, err := decoderFor(&cols[i], fields[i])
		if err != nil {
			return err
		}
		r.h.decs[i] = dec
	}
	for _, k := range r.t.keys {
		i := slices.IndexFunc(fields, func(f rowmodel.Field) bool { return f.Name == k.name })
		if i < 0 {
			return fmt.Errorf("key column %q is not in the result", k.name)
		}
		format, err := keyFormatterFor(&cols[i])
		if err != nil {
			return err
		}
		r.keyCols, r.fmts = append(r.keyCols, i), append(r.fmts, format)
	}
	r.text = make([]string, len(r.keyCols))
	return nil
}

func (r *heldReader) Row(row *mssql.RawRow) error {
	width := len(r.h.decs)
	c := &bufferedChange{values: make([][]byte, width), null: make([]bool, width)}
	for i := range width {
		v, ok := row.Value(i)
		c.values[i], c.null[i] = bytes.Clone(v), !ok
		r.h.bytes += int64(len(v)) + heldRowBytes
	}
	for n, i := range r.keyCols {
		if c.null[i] {
			return fmt.Errorf("key column %q is NULL", r.t.keys[n].name)
		}
		text, err := r.fmts[n](c.values[i])
		if err != nil {
			return err
		}
		r.text[n] = text
	}
	key, err := orderKey(r.t.kinds, r.text)
	if err != nil {
		return err
	}
	r.h.keys = append(r.h.keys, string(key))
	r.h.rows = append(r.h.rows, c)
	return nil
}

// rangeWhere is the condition for keys after next and through hi, either
// empty for no bound.
func rangeWhere(keys []keyColumn, next, hi []string) (string, []any) {
	var clauses []string
	var args []any
	if len(next) > 0 {
		clauses = append(clauses, tupleCmp(keys, ">", next, &args))
	}
	if len(hi) > 0 {
		clauses = append(clauses, tupleCmp(keys, "<=", hi, &args))
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// ReadWindow lands t's next window, anchoring the baseline first when it has
// no anchor.
func (s *cdcSession) ReadWindow(ctx context.Context, w *streamkit.BaselineWindow) (streamkit.BaselineCursor, error) {
	s.run.sink = w.Out
	t := s.baseline.table(w.Table)
	if t == nil {
		return streamkit.BaselineCursor{}, fmt.Errorf("sqlserver continuous: no baseline for %s", w.Table)
	}
	if w.Cursor == nil {
		t.cursor, t.next, t.held = nil, nil, nil
	}
	c, err := s.readWindow(ctx, w, t)
	if err != nil {
		return streamkit.BaselineCursor{}, fmt.Errorf("sqlserver continuous: baseline %s: %w", t.name, err)
	}
	t.cursor = &c
	if c.Done {
		delete(s.baseline.tables, t.name)
	}
	return c.generic()
}

func (s *cdcSession) readWindow(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable) (baselineCursor, error) {
	if t.cursor == nil {
		return s.anchor(ctx, w, t)
	}
	c, err := cursorFrom(*w.Cursor)
	if err != nil {
		return c, err
	}
	if err := w.Begin(ctx, *w.Cursor); err != nil {
		return c, err
	}
	if t.kinds == nil {
		return s.mergeWindow(ctx, t, c)
	}
	return s.landWindow(ctx, w, t, c)
}

// anchor starts t's baseline. Its epoch empties the destination and lands no
// rows. A baseline whose keys Go orders plans its first window's range.
func (s *cdcSession) anchor(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable) (baselineCursor, error) {
	c := baselineCursor{Generation: w.NextGeneration(), baselineAnchor: baselineAnchor{
		ID: rand.Text(), Keys: keyNames(t.keys), Types: t.types, Collations: t.collations, Merge: t.kinds == nil,
	}}
	g, err := c.generic()
	if err != nil {
		return c, err
	}
	if err := w.Begin(ctx, g); err != nil {
		return c, err
	}
	// The change tables apply a table's changes from its anchor on.
	t.cursor = &c
	switch {
	case t.kinds == nil:
		err = t.plan(c)
	case t.rowBytes == 0:
		if err = s.source.estimateRowBytes(ctx, t); err == nil {
			c, err = s.planNext(ctx, w, t, c)
		}
	default:
		c, err = s.planNext(ctx, w, t, c)
	}
	if err != nil || len(c.Hi) > 0 {
		return c, err
	}
	// The change tables deliver every row of a table that is empty now.
	err = s.source.inReadTx(ctx, func(ctx context.Context, q querier) error {
		rows, err := queryKeys(ctx, q, "SELECT TOP (1) 1 FROM "+t.ct.t.qualified)
		c.Done = err == nil && len(rows) == 0
		return err
	})
	return c, err
}

// planNext plans the window after c.Next from the epoch's position.
func (s *cdcSession) planNext(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, c baselineCursor) (baselineCursor, error) {
	var err error
	if c.Hi, err = s.planWindow(ctx, t, c.Next); err != nil {
		return c, err
	}
	c.Since = string(w.At.Value)
	return c, t.plan(c)
}

// landWindow lands the held rows no change reached, and plans the next range.
func (s *cdcSession) landWindow(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, c baselineCursor) (baselineCursor, error) {
	h := t.held
	if h == nil {
		return c, errors.New("window landed before it was read")
	}
	if len(h.rows) > 0 {
		t.rowBytes = h.bytes / int64(len(h.rows))
	}
	if err := w.KnownNewKeys(ctx, landingName(t.name, c)); err != nil {
		return c, err
	}
	wr, err := s.run.writer(t.ct)
	if err != nil {
		return c, err
	}
	var scratch rowReader
	for i, row := range h.rows {
		if t.changed[h.keys[i]] {
			continue
		}
		for j, dec := range h.decs {
			if row.null[j] {
				wr.Null()
				continue
			}
			if err := dec(&scratch, wr, row.values[j]); err != nil {
				return c, fmt.Errorf("column %q: %w", t.ct.t.schema.Fields[j].Name, err)
			}
		}
		if err := wr.EndRow(rowmodel.Meta{}); err != nil {
			return c, err
		}
	}
	if len(c.Hi) > 0 {
		c.Next = c.Hi
		return s.planNext(ctx, w, t, c)
	}
	c.Done = true
	return c, nil
}

// mergeWindow lands the next window of t's rows after Next, which merge.
func (s *cdcSession) mergeWindow(ctx context.Context, t *baselineTable, c baselineCursor) (baselineCursor, error) {
	wr, err := s.run.writer(t.ct)
	if err != nil {
		return c, err
	}
	limit := s.source.windowRows()
	tbl := t.ct.t
	r := &rowReader{schema: tbl.schema, keyNames: keyNames(t.keys), open: func() (arrowbatch.RowWriter, error) { return wr, nil }}
	where, args := rangeWhere(t.keys, c.Next, nil)
	query := fmt.Sprintf("SELECT TOP (%d) %s FROM %s t%s ORDER BY %s OPTION (MAXDOP 1)", limit, tbl.selectList, tbl.qualified, where, keyOrder(t.keys, ""))
	err = s.source.inReadTx(ctx, func(ctx context.Context, q querier) error { return readRows(ctx, q, query, args, r) })
	if err != nil {
		return c, err
	}
	// The window does not wait for the change tables, so it may read before
	// the session learns the key's collation changed. Read after the window,
	// an unchanged collation is the one the window paged in.
	current, err := s.source.tableMeta(ctx, t.name)
	if err != nil {
		return c, err
	}
	var collations []string
	for _, k := range current.pks {
		collations = append(collations, k.collation)
	}
	if !slices.Equal(collations, t.collations) {
		return c, fmt.Errorf("the collation of %s's key changed during the session", t.name)
	}
	if r.n > 0 {
		c.Next = slices.Clone(r.key.vals)
	}
	c.Done = int64(r.n) < limit
	return c, nil
}

// planWindow returns the last key of the window after next, or nil when the
// window runs to the end of the table. It reads at the source's isolation, so
// under SNAPSHOT a writer's open transaction does not hold it up.
func (s *cdcSession) planWindow(ctx context.Context, t *baselineTable, next []string) ([]string, error) {
	where, args := rangeWhere(t.keys, next, nil)
	selected := make([]string, len(t.keys))
	for i, k := range t.keys {
		selected[i] = keyValue(k.decl, k.ref())
	}
	query := fmt.Sprintf("SELECT %s FROM %s t%s ORDER BY %s OFFSET %d ROWS FETCH NEXT 1 ROWS ONLY",
		strings.Join(selected, ", "), t.ct.t.qualified, where, keyOrder(t.keys, ""), s.source.heldRows(t)-1)
	var rows [][]string
	err := s.source.inReadTx(ctx, func(ctx context.Context, q querier) error {
		var err error
		rows, err = queryKeys(ctx, q, query, args...)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("plan window: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// landingName names a window's rows: its anchor and the range the epoch before
// it certified.
func landingName(table string, c baselineCursor) string {
	text, _ := json.Marshal([2][]string{c.Next, c.Hi})
	return fmt.Sprintf("%s@%s/%x", table, c.ID, sha256.Sum256(text))
}

// Holding is false: a window's rows land in its own epoch.
func (*cdcSession) Holding() bool { return false }

// Close drops a held window. The next session reads it again.
func (s *cdcSession) Close(context.Context) {
	if s.baseline == nil {
		return
	}
	for _, t := range s.baseline.tables {
		t.held = nil
	}
}
