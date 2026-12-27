package postgres

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

// A continuous stream reads each table's baseline in windows of heap blocks,
// one table at a time, interleaved with WAL. Every window is its own epoch, so
// a baseline survives worker restarts window by window, no snapshot outlives a
// window, and the slot is acknowledged as the stream goes.
//
// A table's baseline starts at an anchor: an ordinary snapshot and the WAL
// insert position read right after it. The first window reads the snapshot
// itself and empties the destination. WAL applies to the table by transaction,
// those the snapshot does not see. A transaction it sees committed below the
// position, so only those below it are looked up, and transaction ids are never
// compared far from the anchor.
//
// A row whose version predates the snapshot's xmin is in no WAL the stream
// applies. It lands as a plain insert under a KnownNewKeys control. Every other
// row a window sees goes through merge, in one epoch before the log next reads.
// That is correct whether or not WAL also carries it. A raw xmin that age()
// misreads, such as a frozen tuple's from billions of transactions ago, can
// only send a row to merge, never drop it or land it twice.
//
// WAL is not decoded while a window reads, so a window's rows land before any
// change committed after its snapshot. A window's snapshot must also see every
// transaction the stream already applied, or a row it lands as new could
// shadow a change WAL delivered first. The session checks that.
//
// A destination that cannot be emptied keeps its rows when a baseline starts,
// including those of an earlier start that was never certified. Its sink never
// learns of KnownNewKeys, so every row goes through merge, and WAL applies
// without a floor, so the deletes before the new anchor arrive. A table that
// rejoins a running stream is anchored only once WAL is read as far as it stood
// at open, and until then only its deletes apply. See
// streamkit.BaselineTable.Rejoins.

// BaselineCodec identifies a baseline cursor: how far a table's windows have
// landed since its anchor.
const BaselineCodec = "postgres.baseline.cursor"

// maxAnchorAge re-anchors a baseline before age() can wrap on its xmin.
const maxAnchorAge = 1 << 30

// anchorAttempts bounds how often an anchor is retaken because a relation was
// rewritten under it.
const anchorAttempts = 10

// maxOwedRows bounds the tuple ids held for a merge.
const maxOwedRows = 1 << 20

// mergeCtidBatch bounds the tuple ids one merge query names.
const mergeCtidBatch = 10000

// maxRecent is how many decoded transactions are held before those the server
// already shows as committed are dropped.
const maxRecent = 1 << 16

// unanchoredFloor drops every change to a table whose baseline has no anchor:
// its first window empties the destination and reads what those changes did.
const unanchoredFloor = pglogrepl.LSN(math.MaxUint64)

type baselineRelation struct {
	Name     string `json:"name"`
	Filenode uint32 `json:"filenode"`
}

// pgAnchor is where a table's baseline starts: a snapshot, as pg_snapshot
// prints it, the WAL insert position after it, and the relations read, with
// their filenodes. It is the cursor's opaque anchor.
type pgAnchor struct {
	// ID tells this anchor from every other. Nothing else does: a table read
	// again while the server is idle has the same position and snapshot.
	ID        string             `json:"id"`
	LSN       string             `json:"lsn"`
	Snapshot  string             `json:"snapshot"`
	Relations []baselineRelation `json:"relations"`
	// Pages is how many blocks each window reads, fixed for the baseline so
	// that a replayed window covers the blocks it covered before.
	Pages int `json:"pages"`
	// Replay says WAL applies to the table without a floor. The destination
	// keeps the rows it held before the anchor, so the deletes between the
	// stream's position and the anchor must reach it, and they come after the
	// first window. The other changes there must too, or a key deleted and
	// inserted again would end deleted. Merging them ends at the anchor's
	// state.
	Replay bool `json:"replay,omitempty"`
}

// pgProgress is where the next window starts, the cursor's opaque token. Owed,
// when set, is the first block whose changed rows are not merged yet.
type pgProgress struct {
	// The final window can see changes the log has yet to deliver.
	CopyThrough pglogrepl.LSN `json:"copy_through,omitempty"`
	Rel         int           `json:"rel"`
	Next        int           `json:"next"`
	Owed        *pgBlock      `json:"owed,omitempty"`
}

type pgBlock struct {
	Rel   int `json:"rel"`
	Block int `json:"block"`
}

// baselineCursor is the decoded streamkit.BaselineCursor of one table.
type baselineCursor struct {
	Generation int
	Seq        int
	pgAnchor
	pgProgress
	Done bool
}

// floor is the commit position from which the table's WAL applies whatever the
// anchor's snapshot sees, and that snapshot.
func (c baselineCursor) floor() (pglogrepl.LSN, pgSnapshot, error) {
	point, err := pglogrepl.ParseLSN(c.LSN)
	if err != nil {
		return 0, pgSnapshot{}, err
	}
	snap, err := parsePgSnapshot(c.Snapshot)
	if c.Replay {
		point = 0
	}
	return point, snap, err
}

// xmin32 is the anchor snapshot's xmin as the 32-bit xid a tuple's xmin
// compares to.
func (c baselineCursor) xmin32() (string, error) {
	snap, err := parsePgSnapshot(c.Snapshot)
	return strconv.FormatUint(snap.xmin&math.MaxUint32, 10), err
}

// generic is the cursor the driver stores.
func (c baselineCursor) generic() (streamkit.BaselineCursor, error) {
	g := streamkit.BaselineCursor{Generation: c.Generation, Seq: c.Seq, Owed: c.Owed != nil, Done: c.Done}
	err := g.Encode(c.pgAnchor, c.pgProgress)
	return g, err
}

func (c baselineCursor) position() (filament.Position, error) {
	g, err := c.generic()
	if err != nil {
		return filament.Position{}, err
	}
	return g.Position(BaselineCodec)
}

func parseBaselineCursor(p filament.Position) (baselineCursor, error) {
	g, err := streamkit.ParseBaselineCursor(BaselineCodec, p)
	if err != nil {
		return baselineCursor{}, err
	}
	return cursorFrom(g)
}

// cursorFrom decodes the driver's cursor and checks its ranges.
func cursorFrom(g streamkit.BaselineCursor) (baselineCursor, error) {
	c := baselineCursor{Generation: g.Generation, Seq: g.Seq, Done: g.Done}
	if err := g.Decode(&c.pgAnchor, &c.pgProgress); err != nil {
		return c, fmt.Errorf("postgres: baseline cursor: %w", err)
	}
	if _, _, err := c.floor(); err != nil {
		return c, fmt.Errorf("postgres: baseline cursor anchor: %w", err)
	}
	if c.Pages <= 0 || c.Rel < 0 || c.Next < 0 || c.Rel > len(c.Relations) || g.Owed != (c.Owed != nil) || !c.owedInRange() {
		return c, errors.New("postgres: baseline cursor out of range")
	}
	return c, nil
}

// owedInRange reports that the owed blocks were read.
func (c baselineCursor) owedInRange() bool {
	if c.Owed == nil {
		return true
	}
	if c.Owed.Rel < 0 || c.Owed.Block < 0 {
		return false
	}
	return c.Owed.Rel < c.Rel || (c.Owed.Rel == c.Rel && c.Owed.Block < c.Next)
}

// pgSnapshot is a parsed snapshot as txid_current_snapshot prints it:
// xmin:xmax:xip,... PostgreSQL 13 renamed it pg_current_snapshot, and kept the
// old name.
type pgSnapshot struct {
	xmin, xmax uint64
	xip        []uint64
}

func parsePgSnapshot(text string) (pgSnapshot, error) {
	parts := strings.Split(text, ":")
	if len(parts) != 3 {
		return pgSnapshot{}, fmt.Errorf("postgres: malformed snapshot %q", text)
	}
	var s pgSnapshot
	var err error
	if s.xmin, err = strconv.ParseUint(parts[0], 10, 64); err != nil {
		return pgSnapshot{}, fmt.Errorf("postgres: snapshot xmin %q: %w", text, err)
	}
	if s.xmax, err = strconv.ParseUint(parts[1], 10, 64); err != nil {
		return pgSnapshot{}, fmt.Errorf("postgres: snapshot xmax %q: %w", text, err)
	}
	if parts[2] != "" {
		for _, raw := range strings.Split(parts[2], ",") {
			x, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				return pgSnapshot{}, fmt.Errorf("postgres: snapshot xip %q: %w", text, err)
			}
			s.xip = append(s.xip, x)
		}
	}
	return s, nil
}

// sees reports whether a committed top-level transaction, named by the 32-bit
// xid pgoutput carries, is visible in the snapshot. The full xid is the one
// nearest xmax, so the transaction must have run within two billion of it.
func (s pgSnapshot) sees(xid uint32) bool {
	behind := int32(uint32(s.xmax) - xid) //nolint:gosec // the low 32 bits are the xid, and their difference wraps
	if behind <= 0 {
		return false
	}
	full := s.xmax - uint64(behind)
	return full < s.xmin || !slices.Contains(s.xip, full)
}

// baselineTable is what windows need of a table beside its WAL.
type baselineTable struct {
	name string
	dec  *rowDecoder
}

// owedRows are the tuple ids of one relation's rows that windows left to merge.
type owedRows struct {
	rel   int
	ctids []string
}

// baselineWork is what the session's windows share. tables loses each table
// once its baseline is read.
type baselineWork struct {
	tables map[string]*baselineTable
	// owed are the current table's rows left to merge, and owing how many.
	owed  []owedRows
	owing int
	// writers are the transactions that had written to a table when a running
	// stream opened again.
	writers map[string][]string
	// recent are the transactions decoded since the last window snapshot that
	// a new one might not see.
	recent []uint32
}

// applied records a decoded transaction, which the next window's snapshot must
// see. Once every baseline is read there is no next window.
func (b *baselineWork) applied(xid uint32) {
	if b == nil || len(b.tables) == 0 {
		return
	}
	b.recent = append(b.recent, xid)
}

// settled drops the transactions snap sees, which every later snapshot does.
func (b *baselineWork) settled(snap pgSnapshot) {
	b.recent = slices.DeleteFunc(b.recent, snap.sees)
}

// boundRecent keeps the decoded transactions from piling up while a table
// waits for its first window, which can be as long as another transaction
// stays open.
func (s *walSession) boundRecent(ctx context.Context) error {
	// The repair snapshot may hold the pool's only connection. A fresh
	// visibility check can wait until the guarded merge ends.
	if s.repair != nil || s.baseline == nil || len(s.baseline.recent) < maxRecent {
		return nil
	}
	var text string
	if err := s.source.pool.QueryRow(ctx, "SELECT txid_current_snapshot()::text").Scan(&text); err != nil {
		return fmt.Errorf("postgres continuous: read snapshot: %w", err)
	}
	snap, err := parsePgSnapshot(text)
	if err != nil {
		return err
	}
	s.baseline.settled(snap)
	return nil
}

// finished drops a table whose baseline is read.
func (b *baselineWork) finished(table string) {
	delete(b.tables, table)
	if len(b.tables) == 0 {
		b.recent = nil
	}
}

// planBaselines chooses the tables the session reads baselines for, and sets
// each one's WAL floor: its anchor, or nothing at all until it has one.
func (s *Source) planBaselines(ctx context.Context, opts filament.StreamOpenOpts, cursors map[string]streamkit.BaselineCursor, fresh bool, decoder *pgCDCRun) (*baselineWork, []streamkit.BaselineTable, error) {
	// A baseline can finish before the stream reads as far as its anchor, so
	// the floor outlives it.
	for table, cursor := range cursors {
		if !cursor.Done {
			continue
		}
		if err := decoder.resumeAnchor(table, cursor); err != nil {
			return nil, nil, err
		}
	}
	if s.snapshotMode != filament.SnapshotInitial {
		return nil, nil, nil
	}
	planned := streamkit.PlanBaselines(opts, cursors, fresh)
	if len(planned) == 0 {
		return nil, nil, nil
	}
	work := &baselineWork{tables: map[string]*baselineTable{}, writers: map[string][]string{}}
	for _, p := range planned {
		pks, err := s.lookupPrimaryKey(ctx, s.schema, p.Name)
		if err != nil {
			return nil, nil, fmt.Errorf("lookup pk %q: %w", p.Name, err)
		}
		dec, err := s.decoderFor(ctx, p.Name, pkNames(pks))
		if err != nil {
			return nil, nil, err
		}
		work.tables[p.Name] = &baselineTable{name: p.Name, dec: dec}
		decoder.unanchor(p.Name)
		if !fresh {
			if work.writers[p.Name], err = s.tableWriters(ctx, p.Name); err != nil {
				return nil, nil, err
			}
		}
		if p.Cursor == nil {
			continue
		}
		if err := decoder.resumeAnchor(p.Name, *p.Cursor); err != nil {
			return nil, nil, err
		}
	}
	return work, planned, nil
}

// unanchor drops a table's WAL until its baseline is anchored.
func (r *pgCDCRun) unanchor(table string) {
	if t := r.tracked[table]; t != nil {
		t.anchorID, t.copyThrough = "", 0
	}
	r.floors[table] = cdcPosition{commit: unanchoredFloor}
	delete(r.anchors, table)
}

// anchor applies a table's WAL from its baseline's anchor.
func (r *pgCDCRun) anchor(table string, c baselineCursor) error {
	point, snap, err := c.floor()
	if err != nil {
		return err
	}
	r.floors[table], r.anchors[table] = cdcPosition{commit: point}, snap
	if t := r.tracked[table]; t != nil {
		t.anchorID, t.copyThrough = c.ID, c.CopyThrough
		if !c.Done {
			t.copyThrough = unanchoredFloor
		}
	}
	return nil
}

func (r *pgCDCRun) resumeAnchor(table string, cursor streamkit.BaselineCursor) error {
	c, err := cursorFrom(cursor)
	if err != nil {
		return err
	}
	return r.anchor(table, c)
}

// ReadWindow lands the current table's next window, or the merge a window
// owes, as one epoch. A window's merge epoch follows its land epoch before
// any WAL.
func (s *walSession) ReadWindow(ctx context.Context, w *streamkit.BaselineWindow) (streamkit.BaselineCursor, error) {
	position, err := pglogrepl.ParseLSN(string(w.At.Value))
	if err != nil {
		return streamkit.BaselineCursor{}, err
	}
	s.position = position
	s.decoder.sink = w.Out
	var c *baselineCursor
	if w.Cursor != nil {
		decoded, err := cursorFrom(*w.Cursor)
		if err != nil {
			return streamkit.BaselineCursor{}, err
		}
		c = &decoded
	}
	next, err := s.readBaseline(ctx, w, c)
	if err != nil {
		return streamkit.BaselineCursor{}, err
	}
	if next.Owed == nil && next.Rel >= len(next.Relations) {
		next.Done = true
		if s.decoder.partialUpdates[w.Table] {
			next.CopyThrough, err = insertLSN(ctx, s.source.pool)
			if err != nil {
				return streamkit.BaselineCursor{}, err
			}
		}
		s.decoder.tracked[w.Table].copyThrough = next.CopyThrough
		s.baseline.finished(w.Table)
	}
	return next.generic()
}

// Holding reports rows that windows left to merge, which must land before the
// log delivers later changes to them.
func (s *walSession) Holding() bool { return s.baseline.owing > 0 }

// Close has nothing to release: no snapshot outlives its epoch.
func (s *walSession) Close(context.Context) {}

// Ready reports whether a table's windows see every change this session is
// never sent: one made before the table joined the publication, or one an
// earlier session read. The latter's commit can still be hidden, behind a
// synchronous standby, and nothing records which those are. So the table waits
// for every transaction that had written to it when the session opened.
func (s *walSession) Ready(ctx context.Context, table string) (bool, error) {
	if len(s.baseline.writers[table]) == 0 {
		return true, nil
	}
	now, err := s.source.tableWriters(ctx, table)
	if err != nil {
		return false, err
	}
	s.baseline.writers[table] = slices.DeleteFunc(s.baseline.writers[table], func(w string) bool { return !slices.Contains(now, w) })
	return len(s.baseline.writers[table]) == 0, nil
}

// tableWriters names the open transactions, prepared ones included, that may
// have changed the table. A writer holds its lock until it ends.
func (s *Source) tableWriters(ctx context.Context, table string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT l.virtualtransaction FROM pg_locks l
		JOIN pg_class c ON c.oid = l.relation
		WHERE l.locktype = 'relation' AND l.granted
			AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND l.mode IN ('RowExclusiveLock', 'ShareRowExclusiveLock', 'ExclusiveLock', 'AccessExclusiveLock')
			AND (c.oid = $1::regclass OR c.oid IN (SELECT relid FROM pg_partition_tree($1::regclass)))`, pgx.Identifier{s.schema, table}.Sanitize())
	if err != nil {
		return nil, fmt.Errorf("postgres continuous: writers of %s: %w", table, err)
	}
	writers, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("postgres continuous: writers of %s: %w", table, err)
	}
	return writers, nil
}

// readBaseline reads the table's next window, or merges what earlier windows
// left once the log is due, the table is read through, or it is too much to
// hold. Merging seldom matters: a sink may rewrite much of the table each time.
func (s *walSession) readBaseline(ctx context.Context, w *streamkit.BaselineWindow, c *baselineCursor) (baselineCursor, error) {
	t := s.baseline.tables[w.Table]
	snap, c, err := s.openWindow(ctx, w, t, c)
	if err != nil {
		return baselineCursor{}, err
	}
	defer snap.close(context.WithoutCancel(ctx))
	// Rows owed and not held are those of a session that ended. It may have
	// been about to read the log.
	if c.Owed != nil && (w.LogNext || !s.Holding() || c.Rel >= len(c.Relations) || s.baseline.owing >= maxOwedRows) {
		return s.mergeOwed(ctx, w, t, snap, *c)
	}
	return s.landWindow(ctx, w, t, snap, *c)
}

// openWindow returns the snapshot t's next window reads, with the cursor moved
// to the relation it reads, pinned. It anchors t first when it has no anchor,
// a relation it reads was rewritten or dropped, or age() is about to misread
// its xmin. A partition added since the anchor does not restart the baseline:
// WAL carries what is written to it, and a table partitioned by the hour would
// never finish. Rows a partition held when it was attached are not read, as
// they are not once the baseline is done.
func (s *walSession) openWindow(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, c *baselineCursor) (*snapshot, *baselineCursor, error) {
	if c == nil {
		return s.anchor(ctx, w, t)
	}
	xmin, err := c.xmin32()
	if err != nil {
		return nil, nil, err
	}
	var age int64
	if err := s.source.pool.QueryRow(ctx, "SELECT age($1::xid)", xmin).Scan(&age); err != nil {
		return nil, nil, fmt.Errorf("postgres continuous: anchor age %s: %w", t.name, err)
	}
	if age >= maxAnchorAge {
		return s.anchor(ctx, w, t)
	}
	snap, _, err := s.windowSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	pinned, err := locate(ctx, snap.tx, c)
	if err != nil {
		snap.close(ctx)
		return nil, nil, err
	}
	if pinned {
		return snap, c, nil
	}
	// A rewrite or a drop: block numbers name other rows now, or none.
	snap.close(ctx)
	return s.anchor(ctx, w, t)
}

// anchor starts or restarts t's baseline at a snapshot that sees every
// transaction the stream has decoded, which its first window reads. An append
// destination keeps the rows a restarted baseline sends again. After a rewrite
// block numbers name other rows, so those certified windows sent cannot be
// told apart.
func (s *walSession) anchor(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable) (*snapshot, *baselineCursor, error) {
	s.decoder.unanchor(t.name)
	s.baseline.owed, s.baseline.owing = nil, 0
	for range anchorAttempts {
		snap, c, err := s.tryAnchor(ctx, t)
		if err != nil {
			return nil, nil, err
		}
		if snap == nil {
			continue
		}
		c.Generation = w.NextGeneration()
		// Even a first baseline may find rows there: those of a first window
		// whose worker died before it was certified.
		c.Replay = s.decoder.retains[t.name]
		if err := s.decoder.anchor(t.name, *c); err != nil {
			snap.close(ctx)
			return nil, nil, err
		}
		return snap, c, nil
	}
	return nil, nil, fmt.Errorf("postgres continuous: %s was rewritten during every attempt to start its baseline", t.name)
}

// tryAnchor takes one anchor. It returns none when a relation was rewritten
// around the snapshot: the rows an ALTER TABLE rewrites are new to every
// snapshot before it, which would read the relation as empty. Filenodes are
// therefore read before the snapshot and checked under a lock after it.
func (s *walSession) tryAnchor(ctx context.Context, t *baselineTable) (*snapshot, *baselineCursor, error) {
	names, err := s.source.snapshotRelations(ctx, t.name)
	if err != nil {
		return nil, nil, err
	}
	relations, err := filenodes(ctx, s.source.pool, names)
	if err != nil {
		return nil, nil, err
	}
	snap, text, err := s.windowSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	c := &baselineCursor{pgAnchor: pgAnchor{ID: rand.Text(), Snapshot: text, Relations: relations, Pages: s.source.windowPages()}}
	// A commit is visible before its record is written out when the client does
	// not wait for that, but never before the record is inserted.
	if err := snap.tx.QueryRow(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&c.LSN); err != nil {
		snap.close(ctx)
		return nil, nil, fmt.Errorf("postgres continuous: anchor %s: %w", t.name, err)
	}
	pinned, err := locate(ctx, snap.tx, c)
	if err != nil || !pinned {
		snap.close(ctx)
		return nil, nil, err
	}
	return snap, c, nil
}

// locate moves c past the relations that hold nothing more for it and locks
// those it reads, from the first that is owed a merge, until tx ends, so a
// rewrite cannot move their rows. It reports false when a relation is no longer
// the one c names.
func locate(ctx context.Context, tx pgx.Tx, c *baselineCursor) (bool, error) {
	same, err := unchanged(ctx, tx, c.Relations)
	if err != nil || !same {
		return false, err
	}
	if c.Owed != nil {
		for _, relation := range c.Relations[c.Owed.Rel:c.Rel] {
			if same, err := pin(ctx, tx, relation); err != nil || !same {
				return false, err
			}
		}
	}
	for ; c.Rel < len(c.Relations); c.Rel, c.Next = c.Rel+1, 0 {
		relation := c.Relations[c.Rel]
		if same, err := pin(ctx, tx, relation); err != nil || !same {
			return false, err
		}
		blocks, err := relationBlocks(ctx, tx, relation.Name)
		if err != nil {
			return false, err
		}
		if c.Next < blocks {
			return true, nil
		}
	}
	return true, nil
}

// pin locks a relation against rewrites until tx ends, and reports whether one
// came first. Reading nothing takes the lock a read takes, and needs no more
// than the privileges one does.
func pin(ctx context.Context, tx pgx.Tx, relation baselineRelation) (bool, error) {
	if _, err := tx.Exec(ctx, "SELECT FROM "+relation.Name+" LIMIT 0"); err != nil {
		return false, fmt.Errorf("postgres continuous: lock %s: %w", relation.Name, err)
	}
	return unchanged(ctx, tx, []baselineRelation{relation})
}

// windowSnapshot opens a snapshot for a window that sees every transaction
// the session has applied, and prints it. Visibility trails a decoded commit by
// microseconds, or by a synchronous standby's reply when the server waits for
// one. It waits as long as that takes: a session that gave up would be replaced
// by one that does not know which transactions to wait for.
func (s *walSession) windowSnapshot(ctx context.Context) (*snapshot, string, error) {
	snap, text, err := s.source.snapshotSeeing(ctx, s.baseline.recent)
	if err == nil {
		s.baseline.recent = s.baseline.recent[:0]
	}
	return snap, text, err
}

// snapshotSeeing waits for each decoded transaction to become visible.
func (s *Source) snapshotSeeing(ctx context.Context, xids []uint32) (*snapshot, string, error) {
	for {
		snap, err := s.openSnapshot(ctx)
		if err != nil {
			return nil, "", err
		}
		var text string
		if err := snap.tx.QueryRow(ctx, "SELECT txid_current_snapshot()::text").Scan(&text); err != nil {
			snap.close(ctx)
			return nil, "", err
		}
		parsed, err := parsePgSnapshot(text)
		if err != nil {
			snap.close(ctx)
			return nil, "", err
		}
		if !slices.ContainsFunc(xids, func(x uint32) bool { return !parsed.sees(x) }) {
			return snap, text, nil
		}
		snap.close(ctx)
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// landWindow reads the next block range of t and lands the rows that predate
// its anchor. The window's other rows wait for mergeOwed.
func (s *walSession) landWindow(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, snap *snapshot, c baselineCursor) (baselineCursor, error) {
	g, err := c.generic()
	if err != nil {
		return c, err
	}
	if err := w.Begin(ctx, g); err != nil {
		return c, err
	}
	wr, err := s.decoder.writer(t.name)
	if err != nil {
		return c, err
	}
	if c.Rel >= len(c.Relations) {
		return c, nil
	}
	relation := c.Relations[c.Rel].Name
	blocks, err := relationBlocks(ctx, snap.tx, relation)
	if err != nil {
		return c, err
	}
	// The window may end past the relation. Blocks the relation grows by later
	// hold no row older than the anchor, so a replay of this epoch finds no
	// unchanged row it did not find before, whatever the relation's size.
	hi := c.Next + c.Pages
	step, err := s.source.windowBlocksFrom(ctx, snap.tx, relation)
	if err != nil {
		return c, err
	}
	xmin, err := c.xmin32()
	if err != nil {
		return c, err
	}
	// The name pins the rows: a replay of this epoch reads the same window of
	// the same anchor. A replay of the first window may take a new anchor, and
	// empties the destination again.
	if err := w.KnownNewKeys(ctx, fmt.Sprintf("%s@%s/%d/%d-%d", t.name, c.ID, c.Rel, c.Next, hi)); err != nil {
		return c, err
	}
	ctids, err := landBlocks(ctx, snap.tx, wr, t.dec, relation, c.Next, min(hi, blocks), step, xmin)
	if err != nil {
		return c, fmt.Errorf("postgres continuous: baseline %s: %w", t.name, err)
	}
	if len(ctids) > 0 {
		s.baseline.owed = append(s.baseline.owed, owedRows{rel: c.Rel, ctids: ctids})
		s.baseline.owing += len(ctids)
	}
	if len(ctids) > 0 && c.Owed == nil {
		c.Owed = &pgBlock{Rel: c.Rel, Block: c.Next}
	}
	c.Next = hi
	if hi >= blocks {
		c.Rel, c.Next = c.Rel+1, 0
	}
	return c, nil
}

// windowPages is how many blocks a window reads. shard_pages 0 turns sharding
// off for batch reads, but a window of the whole table would hold back the
// table's WAL, and start over after a restart, for as long as the read takes.
func (s *Source) windowPages() int {
	if s.shardPages <= 0 {
		return defaultShardPages
	}
	return s.shardPages
}

// mergeOwed lands the rows earlier windows left through merge, as snap sees
// them now. A row that is gone, or whose place another took, changed after the
// anchor, so WAL carries what became of it.
func (s *walSession) mergeOwed(ctx context.Context, w *streamkit.BaselineWindow, t *baselineTable, snap *snapshot, c baselineCursor) (baselineCursor, error) {
	g, err := c.generic()
	if err != nil {
		return c, err
	}
	if err := w.Begin(ctx, g); err != nil {
		return c, err
	}
	wr, err := s.decoder.writer(t.name)
	if err != nil {
		return c, err
	}
	only, err := s.unchangedOnly(t.name, c)
	if err == nil && !s.Holding() {
		err = s.rescanOwed(ctx, t, snap, wr, c, only)
	}
	for _, owed := range s.baseline.owed {
		err = cmp.Or(err, s.source.mergeCtids(ctx, snap.tx, wr, t.dec, c.Relations[owed.rel].Name, owed.ctids, only))
	}
	if err != nil {
		return c, fmt.Errorf("postgres continuous: merge baseline %s: %w", t.name, err)
	}
	s.baseline.owed, s.baseline.owing = nil, 0
	c.Owed = nil
	return c, nil
}

// rescanOwed finds the rows an ended session's windows left, by reading their
// blocks again for every row that does not predate the anchor.
func (s *walSession) rescanOwed(ctx context.Context, t *baselineTable, snap *snapshot, wr arrowbatch.RowWriter, c baselineCursor, only *anchorRows) error {
	xmin, err := c.xmin32()
	if err != nil {
		return err
	}
	for rel := c.Owed.Rel; rel < len(c.Relations) && rel <= c.Rel; rel++ {
		relation := c.Relations[rel].Name
		lo, hi := 0, c.Next
		if rel == c.Owed.Rel {
			lo = c.Owed.Block
		}
		if rel < c.Rel {
			if hi, err = relationBlocks(ctx, snap.tx, relation); err != nil {
				return err
			}
		}
		step, err := s.source.windowBlocksFrom(ctx, snap.tx, relation)
		if err != nil {
			return err
		}
		if err := s.source.mergeBlocks(ctx, snap.tx, wr, t.dec, relation, lo, hi, step, xmin, only); err != nil {
			return err
		}
	}
	return nil
}

// anchorRows limits a merge to the rows whose current version the anchor sees,
// as their transaction ids show. A destination that appends every change gets
// a row from either its baseline or the stream, never both: every later version
// is a change the stream delivers. A row written in a subtransaction of one
// running at the anchor still counts as seen, since a snapshot lists only
// top-level transactions. Such a row is sent twice, and none is lost.
type anchorRows struct {
	xmax string
	xip  []string
}

// unchangedOnly returns the limit for a table whose destination appends, or
// nil.
func (s *walSession) unchangedOnly(table string, c baselineCursor) (*anchorRows, error) {
	if !s.decoder.appends[table] {
		return nil, nil
	}
	snap, err := parsePgSnapshot(c.Snapshot)
	if err != nil {
		return nil, err
	}
	only := &anchorRows{xmax: strconv.FormatUint(snap.xmax&math.MaxUint32, 10), xip: []string{}}
	for _, x := range snap.xip {
		only.xip = append(only.xip, strconv.FormatUint(x&math.MaxUint32, 10))
	}
	return only, nil
}

// where is the condition, with its parameters numbered from n.
func (a *anchorRows) where(n int) string {
	if a == nil {
		return ""
	}
	return fmt.Sprintf(" AND age(t.xmin) > age($%d::text::xid) AND NOT t.xmin = ANY($%d::text[]::xid[])", n, n+1)
}

func (a *anchorRows) args(args ...any) []any {
	if a == nil {
		return args
	}
	return append(args, a.xmax, a.xip)
}

// filenodes names each relation's current storage.
func filenodes(ctx context.Context, q rowQuerier, names []string) ([]baselineRelation, error) {
	relations := make([]baselineRelation, len(names))
	for i, name := range names {
		var node int64
		if err := q.QueryRow(ctx, "SELECT pg_relation_filenode($1::regclass)::bigint", name).Scan(&node); err != nil {
			return nil, fmt.Errorf("postgres continuous: filenode %s: %w", name, err)
		}
		relations[i] = baselineRelation{Name: name, Filenode: uint32(node)} //nolint:gosec // an oid
	}
	return relations, nil
}

// unchanged reports that every relation still has the storage it names.
// Catalog lookups see the latest commit whatever snapshot q reads.
func unchanged(ctx context.Context, q rowQuerier, relations []baselineRelation) (bool, error) {
	names, nodes := make([]string, len(relations)), make([]int64, len(relations))
	for i, r := range relations {
		names[i], nodes[i] = r.Name, int64(r.Filenode)
	}
	var changed bool
	err := q.QueryRow(ctx, `SELECT coalesce(bool_or(pg_relation_filenode(to_regclass(r.name))::bigint IS DISTINCT FROM r.node), false)
		FROM unnest($1::text[], $2::bigint[]) AS r(name, node)`, names, nodes).Scan(&changed)
	if err != nil {
		return false, fmt.Errorf("postgres continuous: check relations: %w", err)
	}
	return !changed, nil
}

func relationBlocks(ctx context.Context, q rowQuerier, relation string) (int, error) {
	var blocks int
	if err := q.QueryRow(ctx, `SELECT (pg_relation_size($1::regclass) / current_setting('block_size')::bigint)::int`, relation).Scan(&blocks); err != nil {
		return 0, fmt.Errorf("postgres continuous: size %s: %w", relation, err)
	}
	return blocks, nil
}

// landBlocks reads [lo, hi) of relation in steps of blocks. A row whose
// version predates the anchor xmin is written to w. The tuple ids of the rest
// are returned for merge.
func landBlocks(ctx context.Context, q querier, w arrowbatch.RowWriter, dec *rowDecoder, relation string, lo, hi, step int, xmin string) ([]string, error) {
	sql := fmt.Sprintf("SELECT %s, t.ctid::text, age(t.xmin) > age($3::xid) FROM %s t WHERE t.ctid >= $1::tid AND t.ctid < $2::tid", dec.selectList, relation)
	var ctids []string
	for b := lo; b < hi; b += step {
		if err := landPage(ctx, q, sql, w, dec, &ctids, fmt.Sprintf("(%d,0)", b), fmt.Sprintf("(%d,0)", min(b+step, hi)), xmin); err != nil {
			return nil, err
		}
	}
	return ctids, nil
}

func landPage(ctx context.Context, q querier, sql string, w arrowbatch.RowWriter, dec *rowDecoder, ctids *[]string, args ...any) error {
	rows, err := q.Query(ctx, sql, append([]any{binaryResults}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		raw := rows.RawValues()
		n := len(raw)
		if n < 2 || len(raw[n-1]) != 1 {
			return errors.New("unexpected window row shape")
		}
		if raw[n-1][0] == 0 {
			*ctids = append(*ctids, string(raw[n-2]))
			continue
		}
		if err := dec.appendRow(w, raw); err != nil {
			return fmt.Errorf("read row: %w", err)
		}
		if err := w.EndRow(rowmodel.Meta{}); err != nil {
			return err
		}
	}
	return rows.Err()
}

// mergeBlocks rescans [lo, hi) of relation and writes the rows landBlocks
// leaves for merge.
func (s *Source) mergeBlocks(ctx context.Context, q querier, w arrowbatch.RowWriter, dec *rowDecoder, relation string, lo, hi, step int, xmin string, only *anchorRows) error {
	sql := fmt.Sprintf("SELECT %s FROM %s t WHERE t.ctid >= $1::tid AND t.ctid < $2::tid AND NOT age(t.xmin) > age($3::xid)%s", dec.selectList, relation, only.where(4))
	for b := lo; b < hi; b += step {
		if _, _, err := s.appendPage(ctx, q, sql, w, dec, rowmodel.Meta{}, nil, 0, only.args(fmt.Sprintf("(%d,0)", b), fmt.Sprintf("(%d,0)", min(b+step, hi)), xmin)...); err != nil {
			return err
		}
	}
	return nil
}

// mergeCtids writes the rows at the given tuple ids, as the window's
// snapshot sees them.
func (s *Source) mergeCtids(ctx context.Context, q querier, w arrowbatch.RowWriter, dec *rowDecoder, relation string, ctids []string, only *anchorRows) error {
	sql := fmt.Sprintf("SELECT %s FROM %s t WHERE t.ctid = ANY($1::tid[])%s", dec.selectList, relation, only.where(2))
	for lo := 0; lo < len(ctids); lo += mergeCtidBatch {
		if _, _, err := s.appendPage(ctx, q, sql, w, dec, rowmodel.Meta{}, nil, 0, only.args(ctids[lo:min(lo+mergeCtidBatch, len(ctids))])...); err != nil {
			return err
		}
	}
	return nil
}
