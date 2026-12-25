package mysql

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/stream"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

var _ filament.StreamSource = (*Source)(nil)

// OpenStream opens one binlog dump session that reads from the stream's
// certified GTID set. Only GTIDs are supported, so MySQL needs gtid_mode=ON: a
// GTID set names the same transactions on every server of a topology, so a
// stream survives a failover, where a binlog file and offset would not.
func (s *Source) OpenStream(ctx context.Context, opts filament.StreamOpenOpts) (_ filament.StreamSession, result error) {
	lifecycle, err := stream.NewSourceLifecycle(opts.Attempt, opts.CheckAuthority)
	if err != nil {
		return nil, err
	}
	if s.db == nil || len(opts.Resources) == 0 {
		return nil, s.flavor.continuousErrorf("configured source and resources required")
	}
	if s.snapshotMode != filament.SnapshotNone && s.snapshotMode != filament.SnapshotInitial {
		return nil, s.flavor.continuousErrorf("unsupported snapshot mode")
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	if err := s.checkContinuousServer(ctx, opts); err != nil {
		return nil, err
	}
	if err := s.readNameCase(ctx); err != nil {
		return nil, err
	}
	tracked, err := s.streamTables(ctx, opts.Resources)
	if err != nil {
		return nil, err
	}
	domain := filament.DomainKey{Domain: s.flavor.name() + ":" + opts.Attempt.StreamID, Incarnation: s.database}
	positions, cursors, err := streamkit.SplitBaselineCursors(domain, s.flavor.baselineCodec(), opts.CommittedPositions)
	if err != nil {
		return nil, err
	}
	fresh := len(positions) == 0
	work, planned, err := s.planBaselines(ctx, opts, cursors, fresh, tracked)
	if err != nil {
		return nil, err
	}
	certified, start, err := s.resumeSet(ctx, domain, positions, work.since())
	if err != nil {
		return nil, err
	}
	if err := s.configurePartialTables(ctx, opts, tracked, work, cursors); err != nil {
		return nil, err
	}
	activated := streamkit.PendingMembers(opts)
	if work != nil {
		activated = nil
	}
	head, err := s.gtidExecuted(ctx)
	if err != nil {
		return nil, err
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	// An idle server sends a heartbeat with its position, which tells a
	// waiting window the binlog was read to its end.
	config := s.binlogConfig()
	config.HeartbeatPeriod = time.Second
	// Reopen from certified progress on disconnect. The syncer can retry
	// from before the last XID, replaying rows within this session.
	config.DisableRetrySync = true
	if s.flavor == flavorMariaDB {
		config.RowsEventDecodeFunc = decodeRowsHeader
	}
	syncer := replication.NewBinlogSyncer(config)
	defer func() {
		if result != nil {
			syncer.Close()
		}
	}()
	// The syncer advances the set it is given as it reads.
	streamer, err := syncer.StartSyncGTID(start.Clone())
	if err != nil {
		return nil, s.flavor.continuousErrorf("start binlog at %q: %w", start.String(), err)
	}
	session := &binlogSession{flavor: s.flavor, domain: domain, source: s, committed: start, delivered: certified, tables: tracked, baseline: work}
	baselines := streamkit.NewBaselines(streamkit.BaselinesOptions{Domain: domain, Codec: s.flavor.baselineCodec(), Tables: planned, Reader: session, MembershipRevision: opts.MembershipRevision})
	sessionOpts := streamkit.LogSessionOptions[*replication.BinlogEvent]{
		Fresh: fresh,
		Name:  s.flavor.name() + " continuous", Domain: domain, Codec: GTIDCodec{flavor: s.flavor},
		Start: s.flavor.position(certified), Confirmed: s.flavor.position(certified),
		Lifecycle: lifecycle, CheckAuthority: opts.CheckAuthority,
		Transport: &binlogTransport{flavor: s.flavor, syncer: syncer, streamer: streamer}, Decoder: session,
		Activated: activated,
		// A server sends nothing while it writes a large transaction.
		Head: s.flavor.position(head), Polled: true,
		CurrentHead: func(ctx context.Context) (filament.Position, error) {
			now, err := s.gtidExecuted(ctx)
			if err != nil {
				return filament.Position{}, err
			}
			return s.flavor.position(now), nil
		},
		OnMembership: baselines.MembershipChanged,
	}
	if baselines != nil {
		sessionOpts.Turn = baselines
	}
	return streamkit.NewLogSession(ctx, sessionOpts)
}

func (s *Source) configurePartialTables(ctx context.Context, opts filament.StreamOpenOpts, tracked map[string]*streamTable, work *baselineWork, cursors map[string]streamkit.BaselineCursor) error {
	// A restarted destination may already have applied a later delete than
	// the certified GTID set. Bound that uncertainty on this server only.
	var restart gomysql.Position
	var err error
	for name, t := range tracked {
		if !s.partialAllowed(opts, name) {
			continue
		}
		t.partial = true
		if work.table(name) != nil {
			continue
		}
		if !cursors[name].Done {
			t.partial = false
			continue
		}
		if restart.Name == "" {
			restart, err = s.masterPosition(ctx)
			if err != nil {
				return err
			}
		}
		t.repairThrough = restart
	}
	return nil
}

// checkContinuousServer rejects a server whose binlog cannot carry a stream.
func (s *Source) checkContinuousServer(ctx context.Context, opts filament.StreamOpenOpts) error {
	if s.flavor == flavorMariaDB {
		return s.checkMariaDBContinuousServer(ctx)
	}
	var gtid, format, image, metadata string
	if err := s.db.QueryRowContext(ctx, "SELECT @@gtid_mode, @@binlog_format, @@binlog_row_image, @@binlog_row_metadata").Scan(&gtid, &format, &image, &metadata); err != nil {
		return s.flavor.continuousErrorf("read binlog settings: %w", err)
	}
	if err := s.checkRowValueOptions(ctx); err != nil {
		return err
	}
	switch {
	case !strings.EqualFold(gtid, "ON"):
		return s.flavor.continuousErrorf("gtid_mode is %s, want ON", gtid)
	case !strings.EqualFold(format, "ROW"):
		return s.flavor.continuousErrorf("binlog_format is %s, want ROW", format)
	case !strings.EqualFold(metadata, "FULL"):
		// Only FULL names a change's columns, which tells a change logged
		// before a column change from one after it.
		return s.flavor.continuousErrorf("binlog_row_metadata is %s, want FULL; run SET PERSIST binlog_row_metadata = FULL, or set it in the parameter group on a managed server", metadata)
	}
	if !strings.EqualFold(image, "FULL") {
		partial := strings.EqualFold(image, "MINIMAL") || strings.EqualFold(image, "NOBLOB")
		for _, name := range opts.Resources {
			if !partial || !s.partialAllowed(opts, name) {
				return s.flavor.continuousErrorf("binlog_row_image is %s, want FULL for %s without an initial copy and partial-update merge support", image, name)
			}
		}
	}
	return nil
}

// partialAllowed reports whether a change to name may leave out columns for the
// sink to inherit. A MariaDB stream reads whole rows only.
func (s *Source) partialAllowed(opts filament.StreamOpenOpts, name string) bool {
	return s.flavor != flavorMariaDB && s.snapshotMode == filament.SnapshotInitial && opts.PartialUpdates[name] && !opts.Appends[name]
}

// streamTables loads each streamed table's decoder. Each must have a key.
func (s *Source) streamTables(ctx context.Context, resources []string) (map[string]*streamTable, error) {
	tables := make(map[string]*streamTable, len(resources))
	for _, resource := range resources {
		if _, exists := tables[resource]; exists {
			return nil, s.flavor.continuousErrorf("duplicate resource")
		}
		dec, err := s.decoderFor(ctx, resource)
		if err != nil {
			return nil, s.flavor.continuousErrorf("columns of %s: %w", resource, err)
		}
		if s.flavor == flavorMariaDB {
			if err := s.checkCapturable(ctx, resource, dec); err != nil {
				return nil, err
			}
		}
		if len(dec.pks) == 0 {
			return nil, s.flavor.continuousErrorf("%s requires a primary key", resource)
		}
		tables[resource] = &streamTable{dec: dec}
	}
	return tables, nil
}

// semiSyncGrace is how long past its semi-synchronous timeout a server may
// take to commit a transaction it has logged, and maxExecutedWait the longest a
// stream waits for that.
const (
	semiSyncGrace   = time.Second
	maxExecutedWait = time.Minute
)

// awaitExecuted waits for the server to execute every certified transaction.
// The binlog carries a transaction before its commit, and semi-synchronous
// replication holds that commit until a replica acknowledges it or the
// timeout passes, so a stream certified while a commit waited can restart
// before the server lists it. A server that still lacks one after that is not
// the server that logged it, and the stream needs a resync.
func (s *Source) awaitExecuted(ctx context.Context, certified gomysql.GTIDSet) error {
	wait := semiSyncGrace
	var name string
	var timeout int64
	err := s.db.QueryRowContext(ctx, "SHOW GLOBAL VARIABLES WHERE Variable_name IN ('rpl_semi_sync_source_timeout', 'rpl_semi_sync_master_timeout')").Scan(&name, &timeout)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return s.flavor.continuousErrorf("read the semi-synchronous timeout: %w", err)
	default:
		wait = min(time.Duration(timeout)*time.Millisecond+semiSyncGrace, maxExecutedWait)
	}
	deadline := time.Now().Add(wait)
	for {
		executed, err := s.gtidExecuted(ctx)
		if err != nil {
			return err
		}
		if executed.Contain(certified) {
			return nil
		}
		if time.Now().After(deadline) {
			return s.flavor.continuousErrorf("certified position %q holds transactions the server has not executed after %s; if the server failed over, resync the stream", certified.String(), wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// resumeSet returns the certified set, or what the server has executed for a
// stream with nothing certified, and where the binlog is read from. That is
// the oldest of it and the sets a pending window's changes are tracked from,
// which the certified set contains. The binlog must still hold every
// transaction the start lacks.
func (s *Source) resumeSet(ctx context.Context, domain filament.DomainKey, positions filament.DomainPositions, since []gomysql.GTIDSet) (certified, start gomysql.GTIDSet, err error) {
	executed, err := s.gtidExecuted(ctx)
	if err != nil {
		return nil, nil, err
	}
	certified = executed
	for d, p := range positions {
		if d != domain {
			return nil, nil, filament.ErrPositionIncomparable
		}
		if certified, err = s.flavor.parsePosition(p); err != nil {
			return nil, nil, err
		}
	}
	switch {
	case s.flavor == flavorMariaDB:
		// gtid_binlog_pos holds a transaction once it is logged, so there is
		// nothing to wait for. It holds one sequence number per domain, so one
		// that went back has to be looked for.
		if len(positions) > 0 {
			if err := checkNotBehind(certified, executed); err != nil {
				return nil, nil, err
			}
		}
	case !executed.Contain(certified):
		if err := s.awaitExecuted(ctx, certified); err != nil {
			return nil, nil, err
		}
	}
	start = certified
	for _, set := range since {
		if !certified.Contain(set) {
			return nil, nil, s.flavor.continuousErrorf("a baseline window tracks changes from %q, past the certified position", set.String())
		}
		if start.Contain(set) {
			start = set
		}
	}
	// A MariaDB server refuses a position whose binlog is gone as the dump
	// starts.
	if s.flavor != flavorMariaDB {
		if err := s.checkRetained(ctx, start); err != nil {
			return nil, nil, err
		}
	}
	return certified, start.Clone(), nil
}

// checkRetained fails when the binlog was purged of a transaction after start.
func (s *Source) checkRetained(ctx context.Context, start gomysql.GTIDSet) error {
	var raw string
	if err := s.db.QueryRowContext(ctx, "SELECT @@global.gtid_purged").Scan(&raw); err != nil {
		return s.flavor.continuousErrorf("read gtid_purged: %w", err)
	}
	purged, err := s.flavor.parseGTIDSet(raw)
	if err != nil {
		return s.flavor.continuousErrorf("parse gtid_purged %q: %w", raw, err)
	}
	if !start.Contain(purged) {
		return s.flavor.continuousErrorf("the binlog no longer holds transactions after %q; resync the stream", start.String())
	}
	return nil
}

// streamTable is one streamed table's decoder and the writer its rows go to.
type streamTable struct {
	partial       bool
	repairThrough gomysql.Position
	dec           *rowDecoder
	writer        arrowbatch.RowWriter
}

// binlogSession decodes binlog events for a streamkit.LogSession. Only the
// session's reader calls it.
type binlogSession struct {
	flavor flavor
	repair *imageWindow
	domain filament.DomainKey
	source *Source
	tables map[string]*streamTable
	// committed is every transaction read through. inflight is the GTID of the
	// transaction being read, empty between transactions, and txn the same as
	// a set.
	committed gomysql.GTIDSet
	inflight  string
	txn       gomysql.GTIDSet
	// delivered is the certified set. A transaction in it is read again only
	// for the keys a pending window must not land, and replaying says the
	// one being read is.
	delivered gomysql.GTIDSet
	replaying bool
	// xa says the transaction being read is an XA transaction's changes.
	xa bool
	// read is where in the binlog the events decoded so far end.
	read     gomysql.Position
	out      filament.StreamRecordSink
	seq      uint64
	baseline *baselineWork
	// MariaDB only. standalone says the transaction being read is one
	// statement, and covered is a binlog position a snapshot must reach to
	// hold every transaction read, empty until one is known.
	standalone bool
	covered    gomysql.Position
	held       heldRows
}

var (
	_ streamkit.LogReadGuard                         = (*binlogSession)(nil)
	_ streamkit.LogDecoder[*replication.BinlogEvent] = (*binlogSession)(nil)
	_ streamkit.BaselineReader                       = (*binlogSession)(nil)
	_ streamkit.BaselineGate                         = (*binlogSession)(nil)
	_ streamkit.BaselineAwaiter                      = (*binlogSession)(nil)
)

// InTransaction reports a transaction whose GTID was read and whose commit was
// not.
func (s *binlogSession) InTransaction() bool { return s.inflight != "" }

// Decode applies one binlog event.
func (s *binlogSession) Decode(ctx context.Context, out filament.StreamRecordSink, ev *replication.BinlogEvent) (streamkit.LogStep, error) {
	s.advance(ev)
	step, err := s.decode(ctx, out, ev)
	if err == nil && s.repair != nil && !s.InTransaction() && s.read.Name != "" && s.read.Compare(s.repair.end) >= 0 {
		if s.repair.missing != 0 {
			err = s.flavor.continuousErrorf("%d missing predecessors without corresponding deletes through %s", s.repair.missing, s.repair.end)
		}
		s.EndRead()
	}
	return step, err
}

// advance moves the binlog position read through to the end of ev. A rotate
// names the next file, and a heartbeat where the server is, past any
// transaction it skipped. A compressed transaction's events are inside it.
func (s *binlogSession) advance(ev *replication.BinlogEvent) {
	switch e := ev.Event.(type) {
	case *replication.RotateEvent:
		s.read = gomysql.Position{Name: string(e.NextLogName), Pos: logOffset(e.Position)}
		return
	case *replication.HeartbeatEvent:
		if e.Filename != "" {
			s.read.Name = e.Filename
		}
		if pos := logOffset(e.Offset); pos > 0 {
			s.read.Pos = pos
			return
		}
	}
	if ev.Header.LogPos > 0 {
		s.read.Pos = ev.Header.LogPos
	}
}

// logOffset narrows an offset in a binlog file, which the protocol keeps in 32
// bits. One out of range reads as the file's start, which is past no boundary.
func logOffset(v uint64) uint32 {
	if v > math.MaxUint32 {
		return 0
	}
	return uint32(v)
}

func (s *binlogSession) decode(ctx context.Context, out filament.StreamRecordSink, ev *replication.BinlogEvent) (streamkit.LogStep, error) {
	s.out = out
	step := streamkit.LogStep{Bytes: int64(ev.Header.EventSize)}
	if payload, ok := ev.Event.(*replication.TransactionPayloadEvent); ok {
		// A compressed transaction: its events, read in order.
		for _, inner := range payload.Events {
			got, err := s.decode(ctx, out, inner)
			if err != nil {
				return step, err
			}
			step.Rows += got.Rows
			if len(got.Completed.Value) > 0 {
				step.Completed = got.Completed
			}
		}
		return step, nil
	}
	switch e := ev.Event.(type) {
	case *replication.FormatDescriptionEvent:
		s.held.format = ev.RawData
	case *replication.MariadbGTIDEvent:
		return step, s.beginMariaDB(ctx, e)
	case *replication.GTIDEvent:
		return step, s.begin(ctx, e)
	case *replication.GtidTaggedLogEvent:
		// A transaction a writer tagged, on MySQL 8.4.
		return step, s.begin(ctx, &e.GTIDEvent)
	case *replication.TableMapEvent:
		if s.flavor == flavorMariaDB {
			return step, s.hold(e, ev)
		}
	case *replication.RowsEvent:
		if s.flavor == flavorMariaDB {
			return step, s.hold(e.Table, ev)
		}
		rows, err := s.rows(ctx, ev.Header.EventType, e)
		step.Rows = rows
		return step, err
	case *replication.XIDEvent:
		return s.deliver(ctx, step)
	case *replication.QueryEvent:
		return s.query(ctx, step, e)
	case *replication.ExecuteLoadQueryEvent:
		if !s.replaying {
			return step, s.flavor.errStatementChange()
		}
	}
	if isXAPrepare(ev) {
		return s.deliver(ctx, step)
	}
	return step, nil
}

// hold keeps an event of a streamed table. A transaction read again is only
// wanted for a table with a pending window.
func (s *binlogSession) hold(table *replication.TableMapEvent, ev *replication.BinlogEvent) error {
	wanted := func(name string) bool { return !s.replaying || s.baseline.table(name) != nil }
	return holdCaptured(s.source, &s.held, s.tables, wanted, table, ev)
}

// Release lets go of the rows of a transaction the session stopped inside.
func (s *binlogSession) Release() { s.held.reset() }

// deliver writes the rows the transaction being read held, then commits it.
// Only MariaDB holds rows.
func (s *binlogSession) deliver(ctx context.Context, step streamkit.LogStep) (streamkit.LogStep, error) {
	err := s.held.replay(ctx, s.source.binlogConfig(), func(typ replication.EventType, e *replication.RowsEvent) error {
		rows, err := s.rows(ctx, typ, e)
		step.Rows += rows
		return err
	})
	if err != nil {
		return step, err
	}
	step.Completed, err = s.commit(ctx)
	return step, err
}

func (s *binlogSession) begin(ctx context.Context, e *replication.GTIDEvent) error {
	// The GTID names the transaction's tag, if it has one.
	txn, err := e.GTIDNext()
	if err != nil {
		return s.flavor.continuousErrorf("gtid: %w", err)
	}
	if s.inflight != "" {
		return s.flavor.continuousErrorf("transaction %s began inside %s", txn, s.inflight)
	}
	return s.start(ctx, txn.String(), txn)
}

// start reads transaction id, which is txn as a set.
func (s *binlogSession) start(ctx context.Context, id string, txn gomysql.GTIDSet) error {
	s.inflight = id
	s.txn = txn
	if s.replaying = s.delivered.Contain(s.txn); s.replaying {
		return nil
	}
	at, err := s.after()
	if err != nil {
		return err
	}
	return s.out.Control(ctx, filament.Control{Kind: filament.TxnBegin, Domain: s.domain, Position: at, TxnID: s.inflight})
}

// query handles a statement event. BEGIN and savepoints sit inside a
// transaction, and so does a CREATE TABLE ... SELECT, which logs its rows
// after it and ends at their XID. It is logged with START TRANSACTION after
// its columns, and any table options after that. COMMIT ends one on a table without
// transactions. Reject statement DML before treating DDL as its own transaction.
func (s *binlogSession) query(ctx context.Context, step streamkit.LogStep, e *replication.QueryEvent) (streamkit.LogStep, error) {
	if s.flavor == flavorMariaDB {
		return s.mariadbQuery(ctx, step, e)
	}
	q := strings.ToUpper(strings.TrimSpace(string(e.Query)))
	xa := xaKindOf(q)
	tokens := statementTokens(string(e.Query))
	switch {
	case q == "BEGIN", strings.HasPrefix(q, "SAVEPOINT "), strings.HasPrefix(q, "ROLLBACK TO "), createSelect(tokens), xa == xaInside:
		return step, nil
	case xa == xaOpen:
		s.xa = true
		return step, nil
	case q == "COMMIT", s.replaying, xa == xaOnePhase, xa == xaOutcome:
	default:
		if err := s.source.refuseRowless(tokens, string(e.Schema), maps.Keys(s.tables)); err != nil {
			return step, err
		}
		if err := s.checkLayouts(ctx); err != nil {
			return step, err
		}
	}
	at, err := s.commit(ctx)
	step.Completed = at
	return step, err
}

// checkLayouts fails the session once a statement changed a streamed table's
// columns or made a baseline unsafe. A statement can name tables in any schema,
// so every statement is checked regardless of its default database.
func (s *binlogSession) checkLayouts(ctx context.Context) error {
	if s.flavor == flavorMariaDB && s.baseline != nil {
		if err := s.source.requireInnoDB(ctx, s.source.db, slices.Collect(maps.Keys(s.baseline.tables))); err != nil {
			return err
		}
	}
	for name, t := range s.tables {
		dec, err := s.source.decoderFor(ctx, name)
		if err != nil {
			return s.flavor.continuousErrorf("columns of %s: %w", name, err)
		}
		if !reflect.DeepEqual(dec.schema, t.dec.schema) {
			return s.flavor.continuousErrorf("%s changed during the session", name)
		}
		// A key's collation is not in the schema, but a baseline's windows
		// order by it, merged or not.
		owner := s.baseline.table(name)
		if owner == nil {
			continue
		}
		collations, err := s.source.keyCollations(ctx, s.source.db, name)
		if err != nil {
			return err
		}
		if !slices.Equal(collations, owner.collations) {
			return s.flavor.continuousErrorf("%s changed during the session", name)
		}
		if owner.retains {
			continue
		}
		kinds, err := s.source.keyKinds(ctx, name, len(dec.pks))
		if err != nil {
			return err
		}
		if !slices.Equal(kinds, owner.kinds) {
			return s.flavor.continuousErrorf("%s changed during the session", name)
		}
	}
	return nil
}

// commit ends the transaction being read and reports the position after it,
// or none for one read again.
func (s *binlogSession) commit(ctx context.Context) (filament.Position, error) {
	if s.inflight == "" {
		return filament.Position{}, s.flavor.continuousErrorf("commit without a transaction")
	}
	var at filament.Position
	if !s.replaying {
		var err error
		if at, err = s.after(); err != nil {
			return filament.Position{}, err
		}
		if err := s.out.Control(ctx, filament.Control{Kind: filament.TxnEnd, Domain: s.domain, Position: at, TxnID: s.inflight}); err != nil {
			return filament.Position{}, err
		}
	}
	if err := s.committed.Update(s.inflight); err != nil {
		return filament.Position{}, s.flavor.continuousErrorf("fold %s: %w", s.inflight, err)
	}
	s.inflight, s.txn, s.xa = "", nil, false
	if s.covered.Name != "" && s.read.Compare(s.covered) > 0 {
		s.covered = s.read
	}
	if s.replaying {
		s.replaying = false
		return filament.Position{}, nil
	}
	return at, nil
}

// after is the position once the transaction being read commits. It holds
// every certified transaction, read again yet or not: a server that took over
// from another may log a new transaction before one that was certified.
func (s *binlogSession) after() (filament.Position, error) {
	next := s.committed.Clone()
	if s.delivered != nil {
		if err := s.flavor.mergeGTIDSet(next, s.delivered); err != nil {
			return filament.Position{}, s.flavor.continuousErrorf("fold the certified set: %w", err)
		}
	}
	if err := next.Update(s.inflight); err != nil {
		return filament.Position{}, s.flavor.continuousErrorf("fold %s: %w", s.inflight, err)
	}
	return s.flavor.position(next), nil
}

// rows appends a rows event of a streamed table.
func (s *binlogSession) rows(ctx context.Context, typ replication.EventType, e *replication.RowsEvent) (int, error) {
	if !s.source.inDatabase(string(e.Table.Schema)) {
		return 0, nil
	}
	name, ok := capturedName(s.source, s.tables, string(e.Table.Table))
	if !ok {
		return 0, nil
	}
	t := s.tables[name]
	if s.inflight == "" {
		return 0, s.flavor.continuousErrorf("rows of %s outside a transaction", name)
	}
	sparse := partialImage(e)
	if sparse && !t.partial {
		return 0, s.source.flavor.errPartialImage(name)
	}
	if s.xa {
		return 0, s.source.flavor.errXA(name)
	}
	// A change without column names could be in columns the table had before
	// a reorder, which no count tells.
	if len(e.Table.ColumnName) == 0 {
		return 0, s.flavor.continuousErrorf("a change to %s was logged without column names; set binlog_row_metadata to FULL and resync the entire stream from a new position", name)
	}
	owner := s.baseline.table(name)
	if sparse {
		if isPartialUpdate(typ) {
			return 0, s.source.flavor.errPartialJSON(name)
		}
		if err := prepareImages(t.dec, typ, e); err != nil {
			return 0, s.flavor.continuousErrorf("%s: %w", name, err)
		}
	}
	if s.replaying {
		return 0, s.replay(owner, typ, e)
	}
	// A table read again from its anchor has no use for the changes before it,
	// which may be in the columns it had before. A destination that keeps its
	// rows takes the deletes among them, and the old keys of updates that
	// moved a row, by column name.
	if loggedOther(t.dec, e) && owner != nil && owner.cursor == nil {
		if !owner.retains || (!isDeleteRows(typ) && !isUpdateRows(typ) && !isPartialUpdate(typ)) {
			return 0, nil
		}
		return s.namedDeletes(name, t, typ, e)
	}
	if loggedOther(t.dec, e) {
		return 0, s.flavor.continuousErrorf("a change to %s was logged with columns %d %q, but the table has %d %q; resync the table", name, len(e.Table.ColumnType), e.Table.ColumnNameString(), len(t.dec.types), fieldNames(t.dec))
	}
	if isPartialUpdate(typ) {
		return 0, s.refusePartial(owner, name, e)
	}
	return s.appendRows(ctx, name, t, owner, typ, e, sparse)
}

func (s *binlogSession) appendRows(ctx context.Context, name string, t *streamTable, owner *baselineTable, typ replication.EventType, e *replication.RowsEvent, sparse bool) (int, error) {
	w, err := s.writer(name, t)
	if err != nil {
		return 0, err
	}
	at, err := s.after()
	if err != nil {
		return 0, err
	}
	return appendChanges(t.dec, typ, e.Rows, func(op rowmodel.Operation, row []any, index int) error {
		if owner != nil {
			if owns, err := owner.owns(op, row, s.txn); err != nil || !owns {
				return err
			}
		}
		var missing []int
		if sparse && op == rowmodel.OpUpdate {
			missing = e.SkippedColumns[index]
		}
		if t.partial && (s.repair != nil || len(missing) > 0) {
			var covered bool
			missing, covered, err = s.reconcileImage(ctx, t, owner, op, row, missing)
			if err != nil || covered {
				return err
			}
		}
		if err := t.dec.appendBinlogRow(w, row); err != nil {
			return s.flavor.continuousErrorf("%s row: %w", name, err)
		}
		s.seq++
		return w.EndRow(rowmodel.Meta{Op: op, LSN: string(at.Value), Seq: s.seq, Unchanged: missing})
	})
}

func (s *binlogSession) writer(name string, t *streamTable) (arrowbatch.RowWriter, error) {
	if t.writer != nil {
		return t.writer, nil
	}
	w, err := s.out.Builder(name, 0, t.dec.schema)
	if err != nil {
		return nil, err
	}
	t.writer = w
	return w, nil
}

// appendChanges hands one rows event's changes to push. An update that keeps
// its key is an update of the after image. One that changes it is a delete of
// the before image and an insert of the after image.
func appendChanges(dec *rowDecoder, typ replication.EventType, rows [][]any, push func(rowmodel.Operation, []any, int) error) (int, error) {
	dec.unsign(rows)
	n := 0
	switch {
	case isWriteRows(typ), isDeleteRows(typ):
		op := rowmodel.OpInsert
		if isDeleteRows(typ) {
			op = rowmodel.OpDelete
		}
		for i, row := range rows {
			if err := push(op, row, i); err != nil {
				return n, err
			}
			n++
		}
	case isUpdateRows(typ), isPartialUpdate(typ):
		// A partial update's key columns are whole: only JSON is a diff.
		for i := 0; i+1 < len(rows); i += 2 {
			before, after := rows[i], rows[i+1]
			if dec.keyOf(before) != dec.keyOf(after) {
				if err := push(rowmodel.OpDelete, before, i); err != nil {
					return n, err
				}
				n++
				if err := push(rowmodel.OpInsert, after, i+1); err != nil {
					return n, err
				}
				n++
				continue
			}
			if err := push(rowmodel.OpUpdate, after, i+1); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

// loggedOther reports a change logged in other columns than dec reads: more
// or fewer, or, where the binlog names them, other names or another order. A
// binlog with binlog_row_metadata=MINIMAL names none, so a session that
// resumes across a reorder of columns of one type cannot tell.
func loggedOther(dec *rowDecoder, e *replication.RowsEvent) bool {
	if len(e.Table.ColumnType) != len(dec.types) {
		return true
	}
	names := e.Table.ColumnNameString()
	return len(names) > 0 && !slices.Equal(names, fieldNames(dec))
}

func fieldNames(dec *rowDecoder) []string {
	names := make([]string, len(dec.schema.Fields))
	for i, f := range dec.schema.Fields {
		names[i] = f.Name
	}
	return names
}

// namedDeletes appends deletes logged in other columns than the table has now,
// with their key columns found by name and the rest null. An update deletes
// the key a row moved from, as binlog_row_metadata=FULL names them.
func (s *binlogSession) namedDeletes(name string, t *streamTable, typ replication.EventType, e *replication.RowsEvent) (int, error) {
	names := e.Table.ColumnNameString()
	if len(names) != len(e.Table.ColumnType) {
		return 0, nil
	}
	deleted := e.Rows
	if !isDeleteRows(typ) {
		deleted = nil
		for i := 0; i+1 < len(e.Rows); i += 2 {
			if before, after := e.Rows[i], e.Rows[i+1]; namedKey(t.dec, names, before) != namedKey(t.dec, names, after) {
				deleted = append(deleted, before)
			}
		}
	}
	at, err := s.after()
	if err != nil {
		return 0, err
	}
	w, err := s.writer(name, t)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, logged := range deleted {
		row := make([]any, len(t.dec.types))
		for _, pk := range t.dec.pks {
			at := slices.Index(names, pk.name)
			i := slices.IndexFunc(t.dec.schema.Fields, func(f rowmodel.Field) bool { return f.Name == pk.name })
			if at < 0 || i < 0 || at >= len(logged) {
				return n, nil
			}
			row[i] = logged[at]
		}
		if err := t.dec.appendBinlogRow(w, row); err != nil {
			return n, s.flavor.continuousErrorf("%s row: %w", e.Table.Table, err)
		}
		s.seq++
		if err := w.EndRow(rowmodel.Meta{Op: rowmodel.OpDelete, LSN: string(at.Value), Seq: s.seq}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// namedKey renders the key of a row logged with names, its columns found by
// name.
func namedKey(dec *rowDecoder, names []string, logged []any) string {
	var b strings.Builder
	for _, pk := range dec.pks {
		v := []byte(nil)
		if at := slices.Index(names, pk.name); at >= 0 && at < len(logged) {
			v = valueBytes(logged[at])
		}
		b.WriteString(strconv.Itoa(len(v)))
		b.WriteByte(':')
		b.Write(v)
	}
	return b.String()
}

// refusePartial fails on a partial JSON update the stream would send. One a
// window will read instead, or one to a table read again from its anchor, is
// dropped like any other change it does not own.
func (s *binlogSession) refusePartial(owner *baselineTable, name string, e *replication.RowsEvent) error {
	if owner == nil {
		return s.source.flavor.errPartialJSON(name)
	}
	_, err := appendChanges(owner.dec, replication.PARTIAL_UPDATE_ROWS_EVENT, e.Rows, func(op rowmodel.Operation, row []any, _ int) error {
		owns, err := owner.owns(op, row, s.txn)
		if err != nil || !owns {
			return err
		}
		return s.source.flavor.errPartialJSON(name)
	})
	return err
}
