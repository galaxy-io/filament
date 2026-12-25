package mysql

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

// A continuous stream reads each table's baseline in windows of primary-key
// ranges, one table at a time, between reads of the binlog. Every window is
// its own epoch, so a baseline survives worker restarts window by window, and
// no snapshot outlives a window. Keys survive a table rebuild, so a rebuild
// does not start a baseline over.
//
// Each row has one owner, the window or the binlog, so a destination gets it
// once. That is the DBLog watermark rule. The epoch that lands a window plans
// the next one's range, and from its position on the binlog delivers every
// change to a key up to the end of that range, and records the keys it
// changes. Changes to keys past it are dropped, because a later window reads
// them. A window reads its range at a snapshot that sees every transaction the
// binlog delivered, and holds its rows while the binlog reads on to the
// transactions the snapshot could see. It then lands the rows of the keys no
// change reached since its range was planned. The destination holds nothing of
// them, so they land under a KnownNewKeys control.
//
// The range and the position it was planned at are certified, so a session
// that resumes a window reads the binlog again from that position, to learn
// which keys changed, and delivers nothing it reads before the certified
// position. A replay of a window thus covers the same range, carries the same
// landing name, and lands a subset of the same rows, as the contract for
// KnownNewKeys requires.
//
// A window lands its whole range or nothing, because a replay that stopped at
// a count of rows or bytes could stop at another key than the landing it
// repeats. Rows that gained their keys since the range was planned can make it
// too large to hold. They are the binlog's, so the window is read again
// without them once the binlog has delivered them. If the rows left are too
// large too, the epoch lands none and certifies a cut, the key the next
// window stops at. The rows a replay may land only ever shrink, so a range that
// was landed whole is never cut later.
//
// Comparing a binlog key to a window's range happens in Go, which knows the
// order of integers and of bytes but not of a collation. A table whose key is
// anything else reads windows that merge every row, at the binlog's position.
// The binlog then applies every change from the first window on. A row a
// window sees can repeat a change the binlog delivers after it. Merging makes
// that harmless, but a destination that appends every change keeps both. A
// destination that cannot be emptied takes merged windows too, and the deletes
// that precede its first window.
//
// gtid_executed admits a transaction once its engine commit is done, so a
// snapshot opened after gtid_executed holds a set sees all of it. Under
// semi-synchronous replication the binlog carries a transaction before its
// commit, so a window waits until gtid_executed holds what the binlog
// delivered. The other way round, gtid_executed can lag what a snapshot sees,
// but the binlog cannot: a transaction is written to the binlog before its
// engine commit makes it visible. A window therefore waits for the binlog to be
// read past the end it had once the snapshot was open.

// windowPages is how many pages of rows a window reads.
const windowPages = 100

// defaultWindowMiB is how many MiB of rows a held window plans to read unless
// window_mib says otherwise. A single larger row lands alone.
const defaultWindowMiB = 64

// windowBytes is how many bytes of rows a held window plans to read.
func (s *Source) windowBytes() int64 {
	return int64(cmp.Or(s.windowMiB, defaultWindowMiB)) << 20
}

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
	// Merge says windows merge their rows and the binlog applies every change.
	Merge bool `json:"merge,omitempty"`
}

// baselineProgress is the cursor's opaque token. Next is the last key landed,
// empty before the first window. Hi is the last key of the next window, empty
// when it runs to the end of the table, and Since the GTID set it was planned
// at. Cut is where the next window stops short of Hi, whose changes the binlog
// applies all the same, or empty when it does not. Merged windows have no
// planned range.
type baselineProgress struct {
	Next  []string `json:"next,omitempty"`
	Cut   []string `json:"cut,omitempty"`
	Hi    []string `json:"hi,omitempty"`
	Since string   `json:"since,omitempty"`
	// Keep both limits fixed through cuts and replays across configuration changes.
	RowLimit  int   `json:"row_limit,omitempty"`
	ByteLimit int64 `json:"byte_limit,omitempty"`
}

// baselineCursor is the decoded streamkit.BaselineCursor of one table.
type baselineCursor struct {
	Generation int
	Seq        int
	baselineAnchor
	baselineProgress
	Done bool
}

// through is the last key the next window reads, empty for the table's end.
func (c baselineCursor) through() []string {
	if len(c.Cut) > 0 {
		return c.Cut
	}
	return c.Hi
}

func (c baselineCursor) generic() (streamkit.BaselineCursor, error) {
	g := streamkit.BaselineCursor{Generation: c.Generation, Seq: c.Seq, Done: c.Done}
	err := g.Encode(c.baselineAnchor, c.baselineProgress)
	return g, err
}

func cursorFrom(g streamkit.BaselineCursor) (baselineCursor, error) {
	c := baselineCursor{Generation: g.Generation, Seq: g.Seq, Done: g.Done}
	if err := g.Decode(&c.baselineAnchor, &c.baselineProgress); err != nil {
		return c, fmt.Errorf("baseline cursor: %w", err)
	}
	if c.ID == "" || len(c.Keys) == 0 || len(c.Keys) != len(c.Types) || g.Owed {
		return c, errors.New("baseline cursor out of range")
	}
	for _, key := range [][]string{c.Next, c.Cut, c.Hi} {
		if len(key) != 0 && len(key) != len(c.Keys) {
			return c, errors.New("baseline cursor key out of range")
		}
	}
	// Since is empty for a window planned while the server had logged nothing.
	if (c.Merge && c.Since != "") || c.RowLimit < 0 || c.ByteLimit < 0 {
		return c, errors.New("baseline cursor out of range")
	}
	return c, nil
}

// since is where the binlog's changes to the next window's keys are recorded
// from.
func (c baselineCursor) since(f flavor) (gomysql.GTIDSet, error) {
	set, err := f.parseGTIDSet(c.Since)
	if err != nil {
		return nil, f.errorf("baseline cursor since %q: %w", c.Since, err)
	}
	return set, nil
}

// keyKind is how a key column orders, when Go can tell.
type keyKind uint8

const (
	keySigned keyKind = iota + 1
	keyUnsigned
	keyBytes
)

// orderKey encodes a key so that bytes.Compare orders it as MySQL does.
// Integers are fixed width and big-endian with the sign flipped. Bytes escape
// zero and end in two zeros, so a prefix orders first.
func orderKey(kinds []keyKind, values [][]byte) ([]byte, error) {
	if len(values) != len(kinds) {
		return nil, fmt.Errorf("key has %d values for %d columns", len(values), len(kinds))
	}
	var out []byte
	for i, kind := range kinds {
		v := values[i]
		if v == nil {
			return nil, errors.New("key column is null")
		}
		switch kind {
		case keySigned:
			n, err := strconv.ParseInt(string(v), 10, 64)
			if err != nil {
				return nil, err
			}
			out = binary.BigEndian.AppendUint64(out, uint64(n)^1<<63) //nolint:gosec // the sign flip is the point
		case keyUnsigned:
			n, err := strconv.ParseUint(string(v), 10, 64)
			if err != nil {
				return nil, err
			}
			out = binary.BigEndian.AppendUint64(out, n)
		case keyBytes:
			for _, b := range v {
				out = append(out, b)
				if b == 0 {
					out = append(out, 0xff)
				}
			}
			out = append(out, 0, 0)
		}
	}
	return out, nil
}

// baselineTable is a table whose baseline the session reads, and how its
// binlog changes are owned meanwhile.
type baselineTable struct {
	flavor flavor
	name   string
	dec    *rowDecoder
	pks    []pkColumn
	keyIdx []int
	// kinds orders the key in Go. Nil means windows merge.
	kinds   []keyKind
	retains bool
	appends bool
	// cursor is nil until the baseline is anchored.
	cursor *baselineCursor
	// next is the order key of the last key landed, nil before any, and hi
	// the next window's last, nil to the end.
	next, hi []byte
	// since is where changed records the keys up to hi that the binlog
	// changed.
	since   gomysql.GTIDSet
	changed map[string]bool
	held    *heldWindow
	// rowBytes is how many bytes a held row takes, as the last window held
	// them, or as the server estimates before any. Zero is unknown.
	rowBytes int64
	// collations are the key columns' collations when the baseline was
	// planned.
	collations []string
}

// plan sets the range the binlog owns up to, from since on.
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
	t.since, err = c.since(t.flavor)
	return err
}

// heldWindow is a window's rows and their order keys, kept until the binlog
// reaches every transaction its snapshot could see.
type heldWindow struct {
	rows        [][][]byte
	keys        []string
	more        bool   // only a prefix of the window's range fit
	overflowKey string // first row that did not fit
	// bytes is what the rows take.
	bytes int64
	// end is where the binlog ended once the window's snapshot was open:
	// every transaction the snapshot sees is before it. through is
	// gtid_executed then, which the binlog reaches about as soon.
	end     gomysql.Position
	through gomysql.GTIDSet
}

// superseded reports whether the binlog changed a held row or the first
// row that did not fit. Either change can let the rest of the range fit.
func (h *heldWindow) superseded(changed map[string]bool) bool {
	return changed[h.overflowKey] || slices.ContainsFunc(h.keys, func(key string) bool { return changed[key] })
}

// owns reports whether the binlog applies a change to a row in transaction
// txn, and records a key of the planned window that it changes.
func (t *baselineTable) owns(op rowmodel.Operation, row []any, txn gomysql.GTIDSet) (bool, error) {
	if t.cursor == nil {
		return op == rowmodel.OpDelete && t.retains, nil
	}
	if t.kinds == nil {
		return true, nil
	}
	values := make([][]byte, len(t.keyIdx))
	for i, c := range t.keyIdx {
		if c < len(row) && row[c] != nil {
			values[i] = valueBytes(row[c])
		}
	}
	key, err := orderKey(t.kinds, values)
	if err != nil {
		return false, t.flavor.continuousErrorf("key of %s: %w", t.name, err)
	}
	if t.hi != nil && bytes.Compare(key, t.hi) > 0 {
		return false, nil
	}
	if (t.next == nil || bytes.Compare(key, t.next) > 0) && !t.since.Contain(txn) {
		t.changed[string(key)] = true
	}
	return true, nil
}

func (f flavor) errAppendRestart(name string) error {
	return f.continuousErrorf("the schema of %s changed during its baseline; restarting the copy would duplicate appended rows; start a new copy into an empty destination", name)
}

// replay records the keys a transaction read again changes. A table whose
// columns no longer fit it can start over only if it can replace rows.
func (s *binlogSession) replay(t *baselineTable, typ replication.EventType, e *replication.RowsEvent) error {
	if t == nil || t.cursor == nil || t.kinds == nil {
		return nil
	}
	if loggedOther(t.dec, e) {
		if t.appends {
			return t.flavor.errAppendRestart(t.name)
		}
		t.cursor = nil
		return nil
	}
	_, err := appendChanges(t.dec, typ, e.Rows, func(op rowmodel.Operation, row []any, _ int) error {
		_, err := t.owns(op, row, s.txn)
		return err
	})
	return err
}

// cursorKey is the order key of a cursor's key, nil for none.
func (t *baselineTable) cursorKey(key []string) ([]byte, error) {
	if len(key) == 0 || t.kinds == nil {
		return nil, nil
	}
	values := make([][]byte, len(key))
	for i, v := range key {
		raw, ok := strings.CutPrefix(v, binaryCheckpointPrefix)
		if !ok || !isBinaryType(t.pks[i].typ) {
			values[i] = []byte(v)
			continue
		}
		decoded, err := base64.RawStdEncoding.DecodeString(raw)
		if err != nil {
			return nil, t.flavor.errorf("baseline cursor key: %w", err)
		}
		values[i] = decoded
	}
	return orderKey(t.kinds, values)
}

// baselineWork is the tables whose baselines the session reads. A table leaves
// once its baseline is done, and the binlog applies all of its changes.
type baselineWork struct {
	tables map[string]*baselineTable
}

func (b *baselineWork) table(name string) *baselineTable {
	if b == nil {
		return nil
	}
	return b.tables[name]
}

// since lists the sets the session's pending windows record changes from.
func (b *baselineWork) since() []gomysql.GTIDSet {
	if b == nil {
		return nil
	}
	var sets []gomysql.GTIDSet
	for _, t := range b.tables {
		if t.since != nil {
			sets = append(sets, t.since)
		}
	}
	return sets
}

// planBaselines chooses the tables the session reads baselines for. A cursor
// whose key no longer matches the table, or that merges where the table no
// longer does or the reverse, is left for a new anchor.
func (s *Source) planBaselines(ctx context.Context, opts filament.StreamOpenOpts, cursors map[string]streamkit.BaselineCursor, fresh bool, tracked map[string]*streamTable) (*baselineWork, []streamkit.BaselineTable, error) {
	if s.snapshotMode != filament.SnapshotInitial {
		return nil, nil, nil
	}
	planned := streamkit.PlanBaselines(opts, cursors, fresh)
	if len(planned) == 0 {
		return nil, nil, nil
	}
	// A window is read from a snapshot, which matches the binlog position it
	// names for InnoDB rows only. MySQL's stream has long read other engines.
	if s.flavor == flavorMariaDB {
		names := make([]string, len(planned))
		for i, p := range planned {
			names[i] = p.Name
		}
		if err := s.requireInnoDB(ctx, s.db, names); err != nil {
			return nil, nil, err
		}
	}
	work := &baselineWork{tables: map[string]*baselineTable{}}
	for i, p := range planned {
		dec := tracked[p.Name].dec
		keyIdx, err := dec.indexOf(pkNames(dec.pks))
		if err != nil {
			return nil, nil, err
		}
		t := &baselineTable{flavor: s.flavor, name: p.Name, dec: dec, pks: dec.pks, keyIdx: keyIdx, retains: opts.Retains[p.Name], appends: opts.Appends[p.Name]}
		if t.collations, err = s.keyCollations(ctx, s.db, p.Name); err != nil {
			return nil, nil, err
		}
		if !t.retains {
			if t.kinds, err = s.keyKinds(ctx, p.Name, len(dec.pks)); err != nil {
				return nil, nil, err
			}
		}
		if t.kinds == nil && t.appends {
			collation := "utf8mb4_0900_bin"
			if s.flavor == flavorMariaDB {
				collation = "utf8mb4_nopad_bin"
			}
			return nil, nil, s.flavor.continuousErrorf("%s has a primary key the server orders by its collation or type, so its baseline merges rows the binlog may send again, which a destination that appends every change would keep twice; give the table a key that orders by its bytes, such as an integer or a %s string, or write it to a destination that merges", p.Name, collation)
		}
		work.tables[p.Name] = t
		if p.Cursor == nil {
			continue
		}
		c, err := cursorFrom(*p.Cursor)
		if err != nil {
			return nil, nil, s.flavor.continuousErrorf("%w", err)
		}
		if !slices.Equal(c.Keys, pkNames(t.pks)) || !slices.Equal(c.Types, pkTypes(t.pks)) || !slices.Equal(c.Collations, t.collations) || c.Merge != (t.kinds == nil) {
			if t.appends {
				return nil, nil, s.flavor.errAppendRestart(t.name)
			}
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

// keyCollations returns the collation of each primary-key column, in key
// order, empty for a column without one.
func (s *Source) keyCollations(ctx context.Context, q querier, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(c.COLLATION_NAME, ''),
			@@character_set_client, COALESCE(@@character_set_results, '')
		FROM information_schema.STATISTICS s
		JOIN information_schema.COLUMNS c
			ON c.TABLE_SCHEMA = s.TABLE_SCHEMA AND c.TABLE_NAME = s.TABLE_NAME AND c.COLUMN_NAME = s.COLUMN_NAME
		WHERE s.TABLE_SCHEMA = ? AND s.TABLE_NAME = ? AND s.INDEX_NAME = 'PRIMARY'
		ORDER BY s.SEQ_IN_INDEX`, s.database, table)
	if err != nil {
		return nil, s.flavor.continuousErrorf("key collations of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var collations []string
	for rows.Next() {
		var collation, client, results string
		if err := rows.Scan(&collation, &client, &results); err != nil {
			return nil, s.flavor.continuousErrorf("key collations of %s: %w", table, err)
		}
		// Text cursor values round-trip through the client. A character set
		// conversion can collapse distinct keys or change their binlog bytes.
		if collation != "" && (client != "utf8mb4" || results != "utf8mb4") {
			return nil, s.flavor.continuousErrorf("text key of %s requires charset=utf8mb4 for the connection and results", table)
		}
		collations = append(collations, collation)
	}
	if err := rows.Err(); err != nil {
		return nil, s.flavor.continuousErrorf("key collations of %s: %w", table, err)
	}
	return collations, nil
}

// keyKinds says how each primary-key column orders, or nil when Go cannot
// tell for one of them: a collated string, a fixed-width binary that pads, a
// prefix key, or a type compared some other way.
func (s *Source) keyKinds(ctx context.Context, table string, n int) ([]keyKind, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.DATA_TYPE, c.COLUMN_TYPE, COALESCE(c.COLLATION_NAME, ''), s.SUB_PART IS NULL
		FROM information_schema.STATISTICS s
		JOIN information_schema.COLUMNS c
			ON c.TABLE_SCHEMA = s.TABLE_SCHEMA AND c.TABLE_NAME = s.TABLE_NAME AND c.COLUMN_NAME = s.COLUMN_NAME
		WHERE s.TABLE_SCHEMA = ? AND s.TABLE_NAME = ? AND s.INDEX_NAME = 'PRIMARY'
		ORDER BY s.SEQ_IN_INDEX`, s.database, table)
	if err != nil {
		return nil, s.flavor.continuousErrorf("key of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	var kinds []keyKind
	whole := true
	for rows.Next() {
		var dataType, columnType, collation string
		var full bool
		if err := rows.Scan(&dataType, &columnType, &collation, &full); err != nil {
			return nil, s.flavor.continuousErrorf("key of %s: %w", table, err)
		}
		kind := s.flavor.keyKindOf(dataType, columnType, collation)
		whole = whole && full && kind != 0
		kinds = append(kinds, kind)
	}
	if err := rows.Err(); err != nil {
		return nil, s.flavor.continuousErrorf("key of %s: %w", table, err)
	}
	if !whole || len(kinds) != n {
		return nil, nil
	}
	return kinds, nil
}

func (f flavor) keyKindOf(dataType, columnType, collation string) keyKind {
	switch {
	case isIntType(dataType) && isUnsignedType(columnType):
		return keyUnsigned
	case isIntType(dataType):
		return keySigned
	case strings.EqualFold(dataType, "varbinary"):
		return keyBytes
	case strings.EqualFold(dataType, "varchar") && (collation == "utf8mb4_0900_bin" || (f == flavorMariaDB && collation == "utf8mb4_nopad_bin")):
		return keyBytes
	}
	return 0
}

// windowRows is how many rows a window plans to read.
func (s *Source) windowRows() int { return max(s.pageSize, 1) * windowPages }

// heldRows is how many rows t's next held window plans to read: a window's
// rows, fewer when they would take more than windowBytes, and a page at least.
func (s *Source) heldRows(t *baselineTable) int {
	rows := s.windowRows()
	if t.rowBytes <= 0 {
		return rows
	}
	return int(max(min(int64(rows), s.windowBytes()/t.rowBytes), int64(max(s.pageSize, 1))))
}

// estimateRowBytes reads the server's estimate of t's row size, which a held
// row of it takes about as much as. A table the server has no statistics for
// yet gets none.
func (s *binlogSession) estimateRowBytes(ctx context.Context, t *baselineTable) error {
	rows, err := s.source.db.QueryContext(ctx, "SELECT AVG_ROW_LENGTH FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", s.source.database, t.name)
	if err != nil {
		return fmt.Errorf("estimate row size: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var size sql.NullInt64
	if rows.Next() {
		if err := rows.Scan(&size); err != nil {
			return fmt.Errorf("estimate row size: %w", err)
		}
	}
	t.rowBytes = size.Int64 + int64(heldRowBytes*len(t.dec.types))
	if !size.Valid || size.Int64 == 0 {
		t.rowBytes = 0
	}
	return rows.Err()
}

// Ready reads a window of a table whose keys Go orders, and holds it until the
// binlog has read every transaction its snapshot could see. A window that did
// not fit is read again if the binlog changed a row that affected the cut.
// Each read leaves out every change the binlog has delivered, so
// the loop ends.
func (s *binlogSession) Ready(ctx context.Context, table string) (bool, error) {
	t := s.baseline.table(table)
	if t == nil || t.cursor == nil || t.kinds == nil {
		return true, nil
	}
	for {
		if t.held == nil {
			if err := s.holdWindow(ctx, t); err != nil {
				return false, err
			}
		}
		if s.inflight != "" || s.read.Name == "" || s.read.Compare(t.held.end) < 0 {
			return false, nil
		}
		if !t.held.more || !t.held.superseded(t.changed) {
			return true, nil
		}
		t.held = nil
	}
}

// Awaiting names the log position the held window of table waits for the
// binlog to reach, as a GTID set. Once the binlog holds it, the window waits
// only for the binlog's end, which comes about as soon.
func (s *binlogSession) Awaiting(table string) (filament.Position, bool) {
	t := s.baseline.table(table)
	if t == nil || t.held == nil || s.committed.Contain(t.held.through) {
		return filament.Position{}, false
	}
	return s.flavor.position(t.held.through), true
}

// holdWindow reads t's next window at a snapshot that sees every transaction
// the binlog delivered, without the rows the binlog is known to have changed.
func (s *binlogSession) holdWindow(ctx context.Context, t *baselineTable) error {
	c := t.cursor
	// Existing cursors were planned with the original fixed 64 MiB cap.
	byteLimit := cmp.Or(c.ByteLimit, int64(defaultWindowMiB<<20))
	limit := c.RowLimit
	if limit == 0 {
		// Older cursors lack a row limit. Let the byte cap decide the cut.
		// Every held row costs at least one column header.
		limit = int(byteLimit / heldRowBytes)
	}
	h := &heldWindow{}
	at, err := s.inSnapshot(ctx, t.name, func(q querier) error {
		where, args := rangeWhere(t.pks, c.Next, c.through())
		rows, err := q.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s t%s ORDER BY %s LIMIT %d", t.dec.selectList, s.source.qualified(t.name), where, keysetOrder(t.pks), limit+len(t.changed)+1), args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		return h.read(rows, t, limit, byteLimit)
	})
	if err != nil {
		return s.flavor.continuousErrorf("baseline %s: %w", t.name, err)
	}
	through, err := s.source.gtidExecuted(ctx)
	if err != nil {
		return err
	}
	// A MariaDB snapshot names the position it sees up to. MySQL's cannot, so
	// its window reads to where the binlog ends by now.
	if s.flavor == flavorMariaDB {
		h.end = at
	} else if h.end, err = s.source.masterPosition(ctx); err != nil {
		return err
	}
	h.through = through
	t.held = h
	return nil
}

func (h *heldWindow) read(rows *sql.Rows, t *baselineTable, limit int, byteLimit int64) error {
	raw := make([]sql.RawBytes, len(t.dec.types))
	dest := make([]any, len(raw))
	for i := range raw {
		dest[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		values := make([][]byte, len(t.keyIdx))
		for i, c := range t.keyIdx {
			values[i] = raw[c]
		}
		key, err := orderKey(t.kinds, values)
		if err != nil {
			return err
		}
		if t.changed[string(key)] {
			continue
		}
		size := int64(len(key) + 40) // key string and row slice headers
		for _, v := range raw {
			size += int64(len(v)) + heldRowBytes
		}
		if len(h.rows) >= limit || (len(h.rows) > 0 && h.bytes+size > byteLimit) {
			h.more = true
			h.overflowKey = string(key)
			break
		}
		h.bytes += size
		row := make([][]byte, len(raw))
		for i, v := range raw {
			row[i] = bytes.Clone(v)
		}
		h.keys = append(h.keys, string(key))
		h.rows = append(h.rows, row)
	}
	return rows.Err()
}

// rangeWhere is the condition for keys after next and through hi, either
// empty for no bound.
func rangeWhere(pks []pkColumn, next, hi []string) (string, []any) {
	var clauses []string
	var args []any
	if len(next) > 0 {
		c, a := tupleCmp(pks, ">", next)
		clauses, args = append(clauses, c), append(args, a...)
	}
	if len(hi) > 0 {
		c, a := tupleCmp(pks, "<=", hi)
		clauses, args = append(clauses, c), append(args, a...)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// inSnapshot runs read in a snapshot that sees every transaction the binlog
// delivered. It waits for gtid_executed to admit them, as long as that takes:
// a semi-synchronous commit waits for a replica or for its timeout. It returns
// the snapshot's binlog position where the server names one.
func (s *binlogSession) inSnapshot(ctx context.Context, table string, read func(querier) error) (gomysql.Position, error) {
	var at gomysql.Position
	if s.flavor == flavorMariaDB {
		return s.inMariaDBSnapshot(ctx, table, read)
	}
	for {
		executed, err := s.source.gtidExecuted(ctx)
		if err != nil {
			return at, err
		}
		if executed.Contain(s.committed) {
			break
		}
		select {
		case <-ctx.Done():
			return at, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return at, s.source.withSnapshotTx(ctx, func(_ context.Context, q querier) error { return read(q) })
}

// ReadWindow lands t's next window, anchoring the baseline first when it has
// no anchor.
func (s *binlogSession) ReadWindow(ctx context.Context, w *streamkit.BaselineWindow) (streamkit.BaselineCursor, error) {
	s.out = w.Out
	t := s.baseline.table(w.Table)
	if t == nil {
		return streamkit.BaselineCursor{}, s.flavor.continuousErrorf("no baseline for %s", w.Table)
	}
	if w.Cursor == nil {
		t.cursor, t.next, t.held = nil, nil, nil
	}
	c, err := s.readWindow(ctx, w, t)
	if err != nil {
		return streamkit.BaselineCursor{}, s.flavor.continuousErrorf("baseline %s: %w", t.name, err)
	}
	t.cursor = &c
	if c.Done {
		if table := s.tables[t.name]; table.partial {
			// A merge window can see a delete ahead of the binlog reader.
			table.repairThrough, err = s.source.masterPosition(ctx)
			if err != nil {
				return streamkit.BaselineCursor{}, err
			}
		}
		delete(s.baseline.tables, t.name)
	}
	return c.generic()
}

func (s *binlogSession) readWindow(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable) (baselineCursor, error) {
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
// rows, so a destination that cannot be emptied holds none from it until a
// later epoch certifies a binlog position. A stream that restarts before then
// starts at the server's position, and would not deliver the deletes between.
// A baseline whose keys Go orders plans its first window's range.
func (s *binlogSession) anchor(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable) (baselineCursor, error) {
	c := baselineCursor{Generation: w.NextGeneration(), baselineAnchor: baselineAnchor{
		ID: rand.Text(), Keys: pkNames(t.pks), Types: pkTypes(t.pks), Collations: t.collations, Merge: t.kinds == nil,
	}}
	g, err := c.generic()
	if err != nil {
		return c, err
	}
	if err := w.Begin(ctx, g); err != nil {
		return c, err
	}
	// The binlog applies a table's changes from its anchor on.
	t.cursor = &c
	switch {
	case t.kinds == nil:
		err = t.plan(c)
	case t.rowBytes == 0:
		if err = s.estimateRowBytes(ctx, t); err == nil {
			c, err = s.planNext(ctx, w, t, c)
		}
	default:
		c, err = s.planNext(ctx, w, t, c)
	}
	if err != nil || len(c.Hi) > 0 {
		return c, err
	}
	// The binlog delivers every row of a table that is empty now.
	_, err = s.inSnapshot(ctx, t.name, func(q querier) error {
		rows, err := q.QueryContext(ctx, "SELECT 1 FROM "+s.source.qualified(t.name)+" LIMIT 1")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		c.Done = !rows.Next()
		return rows.Err()
	})
	return c, err
}

// planNext plans the window after c.Next from the epoch's position.
func (s *binlogSession) planNext(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, c baselineCursor) (baselineCursor, error) {
	var err error
	if c.Hi, err = s.planWindow(ctx, t, c.Next); err != nil {
		return c, err
	}
	c.Since = string(w.At.Value)
	c.RowLimit = s.source.windowRows()
	c.ByteLimit = s.source.windowBytes()
	return c, t.plan(c)
}

// landWindow lands the held rows no change reached, and plans the next range. A
// window that did not fit lands nothing and is cut to the rows it holds.
func (s *binlogSession) landWindow(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, c baselineCursor) (baselineCursor, error) {
	h := t.held
	if h == nil {
		return c, errors.New("window landed before it was read")
	}
	if h.more {
		c.Cut = t.keyOf(h.rows[len(h.rows)-1])
		// The next window is the rows held.
		h.more = false
		return c, nil
	}
	if err := w.KnownNewKeys(ctx, landingName(t.name, c)); err != nil {
		return c, err
	}
	wr, err := s.writer(t.name, s.tables[t.name])
	if err != nil {
		return c, err
	}
	for i, row := range h.rows {
		if t.changed[h.keys[i]] {
			continue
		}
		if err := t.dec.appendRaw(wr, row); err != nil {
			return c, err
		}
		if err := wr.EndRow(rowmodel.Meta{}); err != nil {
			return c, err
		}
	}
	if len(c.Cut) > 0 {
		// The binlog already owns the full planned range. Preserve Hi, Since
		// and the changed keys for its unread suffix, including across restarts.
		c.Next, c.Cut = c.Cut, nil
		t.next, err = t.cursorKey(c.Next)
		t.held = nil
		return c, err
	}
	if len(c.Hi) == 0 {
		c.Done = true
		return c, nil
	}
	if len(h.rows) > 0 {
		t.rowBytes = h.bytes / int64(len(h.rows))
	}
	c.Next = c.Hi
	return s.planNext(ctx, w, t, c)
}

// keyOf is a held row's key as a cursor stores it.
func (t *baselineTable) keyOf(row [][]byte) []string {
	key := make([]string, len(t.keyIdx))
	for i, idx := range t.keyIdx {
		key[i] = t.pks[i].checkpointValue(row[idx])
	}
	return key
}

// mergeWindow lands the next page of t's rows after Next, which merge.
func (s *binlogSession) mergeWindow(ctx context.Context, t *baselineTable, c baselineCursor) (baselineCursor, error) {
	wr, err := s.writer(t.name, s.tables[t.name])
	if err != nil {
		return c, err
	}
	limit := s.source.windowRows()
	var n int
	var last []string
	_, err = s.inSnapshot(ctx, t.name, func(q querier) error {
		where, args := rangeWhere(t.pks, c.Next, nil)
		rows, err := q.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s t%s ORDER BY %s LIMIT %d", t.dec.selectList, s.source.qualified(t.name), where, keysetOrder(t.pks), limit), args...)
		if err != nil {
			return err
		}
		n, last, err = t.dec.appendRows(rows, wr, t.keyIdx, t.pks, 0)
		closeErr := rows.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		// The snapshot still holds the table metadata lock. Check the order
		// on this connection before a second ALTER can restore the old one.
		collations, err := s.source.keyCollations(ctx, q, t.name)
		if err != nil {
			return err
		}
		if !slices.Equal(collations, t.collations) {
			return s.flavor.continuousErrorf("%s changed during the session", t.name)
		}
		return nil
	})
	if err != nil {
		return c, err
	}
	if n > 0 {
		c.Next = last
	}
	c.Done = n < limit
	return c, nil
}

// planWindow returns the last key of the window after next, or nil when the
// window runs to the end of the table.
func (s *binlogSession) planWindow(ctx context.Context, t *baselineTable, next []string) ([]string, error) {
	where, args := rangeWhere(t.pks, next, nil)
	rows, err := s.source.db.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s t%s ORDER BY %s LIMIT 1 OFFSET %d", keysetOrder(t.pks), s.source.qualified(t.name), where, keysetOrder(t.pks), s.source.heldRows(t)-1), args...)
	if err != nil {
		return nil, fmt.Errorf("plan window: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return nil, rows.Err()
	}
	raw := make([]sql.RawBytes, len(t.pks))
	dest := make([]any, len(raw))
	for i := range raw {
		dest[i] = &raw[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, fmt.Errorf("plan window: %w", err)
	}
	hi := make([]string, len(raw))
	for i, v := range raw {
		hi[i] = t.pks[i].checkpointValue(v)
	}
	return hi, rows.Err()
}

// landingName names a window's rows: its anchor and the range the epoch before
// it certified.
func landingName(table string, c baselineCursor) string {
	text, _ := json.Marshal([2][]string{c.Next, c.through()})
	return fmt.Sprintf("%s@%s/%x", table, c.ID, sha256.Sum256(text))
}

// Holding is false: a window's rows land in its own epoch.
func (s *binlogSession) Holding() bool { return false }

// Close drops a held window. The next session reads it again.
func (s *binlogSession) Close(context.Context) {
	if s.baseline == nil {
		return
	}
	for _, t := range s.baseline.tables {
		t.held = nil
	}
}

func (s *Source) qualified(table string) string {
	return quoteIdent(s.database) + "." + quoteIdent(table)
}

// appendRaw appends a held row, nil values being null.
func (d *rowDecoder) appendRaw(w arrowbatch.RowWriter, row [][]byte) error {
	for i, t := range d.types {
		if row[i] == nil {
			w.Null()
			continue
		}
		if err := t.parse(w, row[i]); err != nil {
			return fmt.Errorf("column %q: %w", d.schema.Fields[i].Name, err)
		}
	}
	return nil
}
