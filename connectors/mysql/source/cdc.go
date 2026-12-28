package mysql

// Change-data-capture via the binlog replication protocol. ExtractChanges connects
// as a replica (go-mysql BinlogSyncer), decodes ROW-format events for the requested
// tables, and appends insert/update/delete rows through the same per-type parsers
// as the snapshot reader, so sinks cannot tell the two apart.
//
// A resource without a stream checkpoint is first read in full through one
// consistent snapshot (see snapshotBootstrap). The binlog position captured just
// before that snapshot opens becomes the resource's floor: the change stream
// replays everything after it, so the baseline and the stream share one point.
//
// A run has catch-up semantics: it captures the server's current binlog position as
// a watermark, streams from the oldest resource floor up to that watermark, and
// returns. Re-requesting the run continues from the persisted cursor, so continuous
// CDC is a re-request loop (the same mechanism as snapshot resume). The cursor is a
// stream checkpoint (checkpoint.ModeStream): a GTID set on a gtid_mode=ON server
// (the default — see cdc_gtid.go), else "file:pos". Every row carries it in
// its stream cursor and draining each writer persists the final watermark even for a run that
// saw no changes — without it, an idle run would leave no cursor and the next
// run would bootstrap the resource again.
//
// Requirements on the server: ROW binlog format (the 8.0+ default), binlog retention
// covering the resume window, and REPLICATION SLAVE/CLIENT privileges. Column names
// are not in the binlog (binlog_row_metadata=MINIMAL default), so each table's
// column list is read from information_schema and invalidated on any DDL event; a
// column-count mismatch mid-stream fails the run rather than mis-mapping values.

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"sync"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/checkpoint"
	mysqlconnection "github.com/galaxy-io/filament/connectors/mysql/internal/connection"
	"github.com/galaxy-io/filament/rowmodel"
)

// defaultServerID identifies this client in the replica topology; it must differ
// from the server's and any real replica's server_id. Override with "server_id".
const defaultServerID = 62347

var _ filament.ChangeSource = (*Source)(nil)

// ExtractChanges streams binlog row events from the checkpointed position to the
// position the server reports at call time, pushing one record per changed row.
// The cursor kind is chosen automatically: GTID when the server runs with
// gtid_mode=ON (survives replica promotion — the executed-transaction set is
// global to the topology, binlog file offsets are not), file:pos otherwise.
// Existing file:pos checkpoints keep the file:pos path even on a GTID server,
// so an in-flight stream never jumps cursors mid-run; a new run id migrates.
//
// Resources without a checkpoint are bootstrapped first: read in full through a
// consistent snapshot in this same cycle, then streamed from the position captured
// before that snapshot opened. Every resource therefore has a floor, and a row
// event below its resource's floor is skipped rather than re-delivered.
func (s *Source) ExtractChanges(ctx context.Context, sink arrowbatch.Inlet, opts filament.ChangeExtractOpts) error {
	if s.db == nil {
		return s.errorf("extract changes before configure")
	}
	if len(opts.Resources) == 0 {
		return nil
	}
	if err := s.prepareCapture(ctx, opts.Resources); err != nil {
		return err
	}
	run := newCDCRun(sink, opts.Resources, opts.Limit)
	run.flavor = s.flavor
	bootstrap := resourcesWithoutCheckpoints(opts.Resources, opts.Checkpoints)
	if err := run.prepare(ctx, s, bootstrap); err != nil {
		return err
	}

	if useGTID, err := s.chooseGTID(ctx, opts.Checkpoints); err != nil {
		return err
	} else if useGTID {
		return s.extractChangesGTID(ctx, run, opts, bootstrap)
	}

	floors, err := s.flavor.positionFloors(opts.Checkpoints)
	if err != nil {
		return err
	}
	if len(bootstrap) > 0 {
		var floor gomysql.Position
		capture := func(ctx context.Context) (err error) {
			floor, err = s.masterPosition(ctx)
			return err
		}
		if err := s.snapshotBootstrap(ctx, run, bootstrap, capture); err != nil {
			return err
		}
		for _, resource := range bootstrap {
			floors[resource] = floor
		}
	}
	watermark, err := s.masterPosition(ctx)
	if err != nil {
		return err
	}
	start := oldestPosition(floors)
	// A resource's mark never falls below its floor: a truncated cycle can stop
	// the stream short of a newly bootstrapped resource's snapshot point, and
	// marking it there would replay changes the snapshot already included.
	mark := func(at gomysql.Position) func(string) (string, error) {
		return func(resource string) (string, error) { return posString(laterPosition(at, floors[resource])), nil }
	}

	if posCmp(start, watermark) >= 0 {
		return run.pushStreamMarks(ctx, s, mark(watermark))
	}

	syncer := replication.NewBinlogSyncer(s.binlogConfig())
	defer syncer.Close()
	streamer, err := syncer.StartSync(start)
	if err != nil {
		return s.flavor.cdcErrorf("start sync at %s: %w", posString(start), err)
	}

	pos := start
	// An event ending at or before a resource's floor was delivered by the
	// bootstrap snapshot or a previous cycle.
	run.skip = func(resource string) bool { return posCmp(pos, floors[resource]) <= 0 }

	for {
		ev, err := streamer.GetEvent(ctx)
		if err != nil {
			return s.flavor.cdcErrorf("read event at %s: %w", posString(pos), err)
		}
		if rot, ok := ev.Event.(*replication.RotateEvent); ok {
			pos = gomysql.Position{Name: string(rot.NextLogName), Pos: uint32(rot.Position)} //nolint:gosec // binlog positions fit uint32 by protocol
			continue
		}
		if ev.Header.LogPos > 0 {
			pos.Pos = ev.Header.LogPos
		}

		limited, err := run.pushEvents(ctx, s, ev, posString(pos))
		if err != nil {
			return err
		}
		if limited {
			// Truncated: mark every resource at the current position so a
			// resource that saw no rows this cycle (a just-bootstrapped one in
			// particular) still resumes from here rather than starting over.
			return run.pushStreamMarks(ctx, s, mark(pos))
		}

		if posCmp(pos, watermark) >= 0 {
			return run.pushStreamMarks(ctx, s, mark(pos))
		}
	}
}

// prepareCapture checks that the server's binlog and the tables can be read,
// and reads how the server compares names.
func (s *Source) prepareCapture(ctx context.Context, tables []string) error {
	if s.flavor != flavorMariaDB {
		if err := s.checkRowValueOptions(ctx); err != nil {
			return err
		}
		return s.readNameCase(ctx)
	}
	if err := s.checkBinlog(ctx); err != nil {
		return err
	}
	if err := s.readNameCase(ctx); err != nil {
		return err
	}
	return s.checkAllCapturable(ctx, tables)
}

// chooseGTID decides the cursor kind for this run: GTID when the server supports
// it AND no resource carries a legacy file:pos cursor (continuity beats upgrade —
// jumping cursor kinds mid-stream would need a file:pos → GTID translation the
// binlog does not offer).
func (s *Source) chooseGTID(ctx context.Context, cps map[string]filament.Checkpoint) (bool, error) {
	// Every MariaDB binlog names its transactions by GTID.
	if s.flavor == flavorMariaDB {
		return true, nil
	}
	for _, cp := range cps {
		if cursor, _, ok := checkpoint.ParseStream(cp); ok && !strings.HasPrefix(cursor, gtidCursorPrefix) {
			return false, nil
		}
	}
	return s.gtidMode(ctx)
}

type cdcRun struct {
	flavor    flavor
	sink      arrowbatch.Inlet
	resources []string
	tracked   map[string]bool
	tables    map[string]*cdcTable // decoder cache, invalidated on DDL; writers persist
	// skip reports whether the row event being decoded lies at or below the
	// resource's floor and was therefore already delivered; set by each stream
	// loop over its own cursor kind.
	skip    func(resource string) bool
	seq     uint64
	emitted int
	limit   int
	// xa says the events being read are an XA transaction's changes.
	xa bool
}

// cdcTable is one tracked table's decoder (from information_schema) and the row
// writer its changes append into.
type cdcTable struct {
	dec    *rowDecoder
	writer arrowbatch.RowWriter
}

func newCDCRun(sink arrowbatch.Inlet, resources []string, limit int) *cdcRun {
	tracked := make(map[string]bool, len(resources))
	for _, r := range resources {
		tracked[r] = true
	}
	return &cdcRun{
		sink:      sink,
		resources: resources,
		tracked:   tracked,
		tables:    map[string]*cdcTable{},
		limit:     limit,
	}
}

// clearSchema drops the cached decoders after a DDL event; the writers stay,
// so a table whose columns actually changed fails on the next event rather
// than mis-mapping values.
func (r *cdcRun) clearSchema() {
	for _, t := range r.tables {
		t.dec = nil
	}
}

// statement reads a statement event. An XA transaction's changes are marked
// so a streamed table's among them are refused, a TRUNCATE or partition
// statement that moves a streamed table's rows is refused, and any other
// statement may be DDL: the schema cache is dropped so the next row event reads
// column lists that may have changed.
func (r *cdcRun) statement(s *Source, e *replication.QueryEvent) error {
	switch xaKindOf(string(e.Query)) {
	case xaOpen:
		r.xa = true
		return nil
	case xaInside:
		return nil
	case xaOnePhase:
		r.xa = false
		return nil
	}
	if txnControl(string(e.Query)) {
		return nil
	}
	streamed := func(yield func(string) bool) {
		for table := range r.tracked {
			if !r.skip(table) && !yield(table) {
				return
			}
		}
	}
	if err := s.refuseRowless(s.flavor.statementTokens(string(e.Query)), string(e.Schema), streamed); err != nil {
		return err
	}
	r.clearSchema()
	return nil
}

// readNameCase reads whether the server's names ignore case.
func (s *Source) readNameCase(ctx context.Context) error {
	var lowerCase int
	if err := s.db.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&lowerCase); err != nil {
		return s.flavor.errorf("read lower_case_table_names: %w", err)
	}
	s.foldNames = lowerCase != 0
	return nil
}

// inDatabase reports whether a binlog event's schema is the source's database.
// A server whose names ignore case logs the name as it stores it, which may
// differ in case from the configured one.
func (s *Source) inDatabase(schema string) bool {
	return schema == s.database || s.foldNames && strings.EqualFold(schema, s.database)
}

// capturedName is the captured table a binlog event's table names. A server
// whose names ignore case may log one in another case than it is listed in.
func capturedName[V any](s *Source, captured map[string]V, logged string) (string, bool) {
	if _, ok := captured[logged]; ok {
		return logged, true
	}
	if s.foldNames {
		for name := range captured {
			if strings.EqualFold(name, logged) {
				return name, true
			}
		}
	}
	return "", false
}

// txnControl reports a statement that begins, ends or marks a transaction,
// which changes no table.
func txnControl(query string) bool {
	q := strings.ToUpper(strings.TrimSpace(query))
	return q == "BEGIN" || q == "COMMIT" || q == "ROLLBACK" || strings.HasPrefix(q, "SAVEPOINT ") || strings.HasPrefix(q, "ROLLBACK TO ")
}

func (r *cdcRun) pushRowsEvent(ctx context.Context, s *Source, typ replication.EventType, e *replication.RowsEvent, cursor string) (bool, error) {
	table, ok := capturedName(s, r.tracked, string(e.Table.Table))
	if !ok || !s.inDatabase(string(e.Table.Schema)) || r.skip(table) {
		return false, nil
	}
	if isPartialUpdate(typ) {
		return false, r.flavor.errPartialJSON(table)
	}
	if partialImage(e) {
		return false, r.flavor.errPartialImage(table)
	}
	if r.xa {
		return false, r.flavor.errXA(table)
	}
	t, err := r.table(ctx, s, table, len(e.Table.ColumnType))
	if err != nil {
		return false, err
	}
	n, err := r.pushRows(t, typ, table, e.Rows, cursor)
	if err != nil {
		return false, err
	}
	r.emitted += n
	return r.limit > 0 && r.emitted >= r.limit, nil
}

// pushEvents reads one binlog event at a file position, and reports a run that
// reached its row limit. A compressed transaction is read whole: the position
// is after it.
func (r *cdcRun) pushEvents(ctx context.Context, s *Source, ev *replication.BinlogEvent, cursor string) (bool, error) {
	limited := false
	for _, ev := range binlogEvents(ev) {
		if isXAPrepare(ev) {
			r.xa = false
		}
		switch e := ev.Event.(type) {
		case *replication.QueryEvent:
			if err := r.statement(s, e); err != nil {
				return false, err
			}
		case *replication.ExecuteLoadQueryEvent:
			// A LOAD DATA logged as a statement has an event of its own.
			return false, r.flavor.errStatementChange()
		case *replication.RowsEvent:
			full, err := r.pushRowsEvent(ctx, s, ev.Header.EventType, e, cursor)
			if err != nil {
				return false, err
			}
			limited = limited || full
		}
	}
	return limited, nil
}

// pushStreamMarks drains every resource's writer at the cursor the callback
// reports for it, so the cursor persists even when a resource saw no changes
// this run. The callback lets each mode keep a resource's mark at or above its
// own floor.
func (r *cdcRun) pushStreamMarks(ctx context.Context, s *Source, cursor func(resource string) (string, error)) error {
	// The final position must outrank every row even when checkpoint folds arrive out of order.
	r.seq++
	for _, resource := range r.resources {
		t, err := r.table(ctx, s, resource, -1)
		if err != nil {
			return err
		}
		mark, err := cursor(resource)
		if err != nil {
			return err
		}
		if err := t.writer.Drain(rowmodel.Meta{LSN: mark, Seq: r.seq}); err != nil {
			return err
		}
	}
	return nil
}

// pushRows appends one ROW event's rows, stamped with the stream cursor. Updates
// arrive as (before, after) pairs: an unchanged-key update appends OpUpdate with
// the after image; a key-changing update appends OpDelete(before) +
// OpInsert(after) so the sink's merge keeps exactly one row.
func (r *cdcRun) pushRows(t *cdcTable, typ replication.EventType, table string, rows [][]any, cursor string) (int, error) {
	t.dec.unsign(rows)
	push := func(op rowmodel.Operation, row []any) error {
		if err := t.dec.appendBinlogRow(t.writer, row); err != nil {
			return r.flavor.cdcErrorf("%s row: %w", table, err)
		}
		r.seq++
		return t.writer.EndRow(rowmodel.Meta{Op: op, LSN: cursor, Seq: r.seq})
	}

	n := 0
	switch {
	case isWriteRows(typ):
		for _, row := range rows {
			if err := push(rowmodel.OpInsert, row); err != nil {
				return n, err
			}
			n++
		}
	case isDeleteRows(typ):
		for _, row := range rows {
			if err := push(rowmodel.OpDelete, row); err != nil {
				return n, err
			}
			n++
		}
	case isUpdateRows(typ):
		for i := 0; i+1 < len(rows); i += 2 {
			before, after := rows[i], rows[i+1]
			if t.dec.keyOf(before) == t.dec.keyOf(after) {
				if err := push(rowmodel.OpUpdate, after); err != nil {
					return n, err
				}
				n++
				continue
			}
			if err := push(rowmodel.OpDelete, before); err != nil {
				return n, err
			}
			if err := push(rowmodel.OpInsert, after); err != nil {
				return n + 1, err
			}
			n += 2
		}
	default:
		return 0, r.flavor.cdcErrorf("%s has changes in a %s, which cannot be read", table, typ)
	}
	return n, nil
}

// The compressed events are MariaDB's, logged when log_bin_compress is on. The
// library hands over their rows already decompressed.
func isWriteRows(t replication.EventType) bool {
	return t == replication.WRITE_ROWS_EVENTv0 || t == replication.WRITE_ROWS_EVENTv1 || t == replication.WRITE_ROWS_EVENTv2 ||
		t == replication.MARIADB_WRITE_ROWS_COMPRESSED_EVENT_V1
}

func isDeleteRows(t replication.EventType) bool {
	return t == replication.DELETE_ROWS_EVENTv0 || t == replication.DELETE_ROWS_EVENTv1 || t == replication.DELETE_ROWS_EVENTv2 ||
		t == replication.MARIADB_DELETE_ROWS_COMPRESSED_EVENT_V1
}

func isUpdateRows(t replication.EventType) bool {
	return t == replication.UPDATE_ROWS_EVENTv0 || t == replication.UPDATE_ROWS_EVENTv1 || t == replication.UPDATE_ROWS_EVENTv2 ||
		t == replication.MARIADB_UPDATE_ROWS_COMPRESSED_EVENT_V1
}

// isPartialUpdate reports an update logged with binlog_row_value_options set to
// PARTIAL_JSON. Its after image holds a JSON column as a diff from the before
// image, which the binlog library decodes only in part.
func isPartialUpdate(t replication.EventType) bool {
	return t == replication.PARTIAL_UPDATE_ROWS_EVENT
}

// partialImage reports a rows event logged without some of its columns, as a
// session with binlog_row_image set to MINIMAL or NOBLOB logs it. The binlog
// library leaves the missing values nil, which read as NULL.
func partialImage(e *replication.RowsEvent) bool {
	for _, skipped := range e.SkippedColumns {
		if len(skipped) > 0 {
			return true
		}
	}
	return false
}

func (f flavor) errPartialImage(table string) error {
	return f.errorf("%s has a change in the binlog that leaves out some of its columns, which would read as NULL; set binlog_row_image to FULL on the server and in every session that writes the table, then resync from a new position", table)
}

// xaKind says what an XA statement does to the transaction being read. A
// prepared XA transaction logs its changes under one GTID, ended by an XA
// prepare event, and its outcome under another.
type xaKind int

const (
	xaNone xaKind = iota
	// xaOpen starts an XA transaction, and xaInside sits inside one.
	xaOpen
	xaInside
	// xaOnePhase commits an XA transaction without preparing it.
	xaOnePhase
	// xaOutcome commits or rolls back a prepared XA transaction, a
	// transaction of its own.
	xaOutcome
)

func xaKindOf(query string) xaKind {
	q := strings.ToUpper(strings.Join(strings.Fields(query), " "))
	switch {
	case strings.HasPrefix(q, "XA START"), strings.HasPrefix(q, "XA BEGIN"):
		return xaOpen
	case strings.HasPrefix(q, "XA END"):
		return xaInside
	case strings.HasPrefix(q, "XA COMMIT") && strings.HasSuffix(q, "ONE PHASE"):
		return xaOnePhase
	case strings.HasPrefix(q, "XA COMMIT"), strings.HasPrefix(q, "XA ROLLBACK"):
		return xaOutcome
	}
	return xaNone
}

// isXAPrepare reports the event that ends a prepared XA transaction's changes.
func isXAPrepare(ev *replication.BinlogEvent) bool {
	return ev.Header.EventType == replication.XA_PREPARE_LOG_EVENT
}

func (f flavor) errXA(table string) error {
	return f.errorf("%s was changed in an XA transaction, which the binlog logs apart from its outcome; change the table outside XA transactions, then resync from a new position", table)
}

// rowless is a table whose rows a statement removed or replaced without row
// events, in the schema the statement names or else its default schema.
type rowless struct {
	db, table string
	// partition says a partition statement moved the rows, replaced that the
	// table was created over, dropped that it was removed, and ignored that
	// ALTER IGNORE TABLE may have deleted some, rather than truncated.
	// allTables says the whole database was.
	partition, replaced, dropped, allTables, ignored bool
}

// refuseRowless fails at a TRUNCATE, DROP, replacement, partition or ALTER
// IGNORE statement that removes or moves the rows of one of tables, which the
// binlog does not carry. The binlog keeps the statement as it was written, so
// on a server whose table names ignore case it may name the table in another
// case.
func (s *Source) refuseRowless(tokens []string, schema string, tables iter.Seq[string]) error {
	tokens = withoutSetStatement(tokens)
	if err := s.flavor.checkStatementFormat(tokens); err != nil {
		return err
	}
	moved := rowlessTables(tokens, schema)
	if len(moved) == 0 {
		return nil
	}
	for _, t := range moved {
		if !s.inDatabase(t.db) {
			continue
		}
		for name := range tables {
			if t.allTables || name == t.table || s.foldNames && strings.EqualFold(name, t.table) {
				return t.err(s.flavor, name)
			}
		}
	}
	return nil
}

func (r rowless) err(f flavor, table string) error {
	if r.replaced {
		return f.errorf("%s was replaced by CREATE OR REPLACE TABLE, which the binlog logs as a statement without the rows it deleted; resync from a new position", table)
	}
	if r.dropped {
		return f.errorf("%s was dropped, which the binlog logs as a statement without the rows it deleted; resync from a new position", table)
	}
	if r.ignored {
		return f.errorf("%s was changed by ALTER IGNORE TABLE, which deletes the rows that do not fit and which the binlog logs as a statement without them; resync from a new position", table)
	}
	if r.partition {
		return f.errorf("a partition statement moved rows of %s, which the binlog logs without the rows; resync from a new position", table)
	}
	return f.errorf("%s was truncated, which the binlog logs as a statement without the rows it deleted; resync from a new position", table)
}

func (f flavor) errPartialJSON(table string) error {
	return f.errorf("%s has a partial JSON update in the binlog, which cannot be read whole; set binlog_row_value_options to '' on the server and in every session that writes the table, then resync from a new position", table)
}

// binlogEvents returns the events a compressed transaction carries, or ev.
func binlogEvents(ev *replication.BinlogEvent) []*replication.BinlogEvent {
	if payload, ok := ev.Event.(*replication.TransactionPayloadEvent); ok {
		return payload.Events
	}
	return []*replication.BinlogEvent{ev}
}

// checkRowValueOptions refuses a server that logs JSON updates as diffs.
// Servers before MySQL 8.0.3 have no such option.
func (s *Source) checkRowValueOptions(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SHOW GLOBAL VARIABLES LIKE 'binlog_row_value_options'")
	if err != nil {
		return s.flavor.errorf("read binlog_row_value_options: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var name, value string
	for rows.Next() {
		if err := rows.Scan(&name, &value); err != nil {
			return s.flavor.errorf("read binlog_row_value_options: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return s.flavor.errorf("read binlog_row_value_options: %w", err)
	}
	if strings.Contains(strings.ToUpper(value), "PARTIAL_JSON") {
		return s.flavor.errorf("binlog_row_value_options is PARTIAL_JSON, which logs JSON updates as diffs the binlog library cannot read whole; set it to ''")
	}
	return nil
}

// table returns the tracked table's decoder and writer, reading the decoder
// through to information_schema on a cache miss and opening the writer on first
// use. want is the binlog event's column count (-1 for a stream mark): the binlog
// carries column count but not names (binlog_row_metadata defaults to MINIMAL), so
// a mismatch means the catalog and the event disagree — DDL landed between them —
// and mapping by position would silently put values in wrong columns; fail instead.
func (r *cdcRun) table(ctx context.Context, s *Source, table string, want int) (*cdcTable, error) {
	t := r.tables[table]
	if t == nil {
		t = &cdcTable{}
		r.tables[table] = t
	}
	if t.dec == nil {
		dec, err := s.decoderFor(ctx, table)
		if err != nil {
			return nil, s.flavor.cdcErrorf("columns %q: %w", table, err)
		}
		if s.flavor == flavorMariaDB {
			if err := s.checkCapturable(ctx, table, dec); err != nil {
				return nil, err
			}
		}
		t.dec = dec
	}
	if want >= 0 && len(t.dec.types) != want {
		return nil, s.flavor.cdcErrorf("%q has %d columns in the catalog but %d in the binlog event (concurrent DDL?); re-snapshot the table", table, len(t.dec.types), want)
	}
	if t.writer == nil {
		w, err := r.sink.Builder(table, 0, t.dec.schema)
		if err != nil {
			return nil, err
		}
		t.writer = w
	}
	return t, nil
}

// appendBinlogRow appends one decoded binlog row in column order. Every value
// is taken in its text form ([]byte, string, or a Stringer such as a decimal;
// numbers rendered), the same form the query path parses; binary columns are
// their raw bytes. Enum, set and bit values arrive as integers and are mapped
// back to that form by the column's type.
func (d *rowDecoder) appendBinlogRow(w arrowbatch.RowWriter, row []any) error {
	if len(row) < len(d.types) {
		return fmt.Errorf("row has %d values for %d columns", len(row), len(d.types))
	}
	for i, t := range d.types {
		if row[i] == nil {
			w.Null()
			continue
		}
		var text []byte
		if raw, ok := row[i].(snapshotField); ok {
			text = raw
		} else if t.binlog != nil {
			var err error
			if text, err = t.binlog(row[i]); err != nil {
				return fmt.Errorf("column %q: %w", d.schema.Fields[i].Name, err)
			}
		} else {
			text = valueBytes(row[i])
		}
		if err := t.parse(w, text); err != nil {
			return fmt.Errorf("column %q: %w", d.schema.Fields[i].Name, err)
		}
	}
	return nil
}

// keyOf renders the primary-key tuple with each value length-prefixed, to
// compare an update's before and after images. Length prefixes keep the
// rendering unambiguous whatever bytes a key value contains.
func (d *rowDecoder) keyOf(row []any) string {
	var b strings.Builder
	for _, pk := range d.pks {
		for c, f := range d.schema.Fields {
			if f.Name == pk.name && c < len(row) {
				v := valueBytes(row[c])
				b.WriteString(strconv.Itoa(len(v)))
				b.WriteByte(':')
				b.Write(v)
			}
		}
	}
	return b.String()
}

// valueBytes normalizes a binlog value's textual forms ([]byte, string, or a
// Stringer such as a decimal) to bytes; numbers are rendered.
func valueBytes(v any) []byte {
	switch t := v.(type) {
	case []byte:
		return t
	case string:
		return []byte(t)
	case fmt.Stringer:
		return []byte(t.String())
	default:
		return []byte(fmt.Sprint(t))
	}
}

// masterPosition reads the server's current binlog write position. MySQL 8.2
// renamed the statement; try the new spelling first.
func (s *Source) masterPosition(ctx context.Context) (gomysql.Position, error) {
	return binlogEnd(ctx, s.db)
}

func binlogEnd(ctx context.Context, q querier) (gomysql.Position, error) {
	for _, stmt := range []string{"SHOW BINARY LOG STATUS", "SHOW MASTER STATUS"} {
		rows, err := q.QueryContext(ctx, stmt)
		if err != nil {
			continue
		}
		pos, err := scanPosition(rows)
		_ = rows.Close()
		if err != nil {
			return gomysql.Position{}, err
		}
		return pos, nil
	}
	return gomysql.Position{}, fmt.Errorf("mysql cdc: cannot read binlog position (is log_bin enabled and REPLICATION CLIENT granted?)")
}

// scanPosition pulls (file, position) out of a SHOW … STATUS result, tolerating the
// varying trailing columns across server versions.
func scanPosition(rows interface {
	Columns() ([]string, error)
	Next() bool
	Scan(...any) error
	Err() error
},
) (gomysql.Position, error) {
	colNames, err := rows.Columns()
	if err != nil {
		return gomysql.Position{}, err
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return gomysql.Position{}, err
		}
		return gomysql.Position{}, fmt.Errorf("mysql cdc: binlog status returned no rows (log_bin disabled?)")
	}
	var file string
	var pos uint32
	dest := make([]any, len(colNames))
	var discard any
	for i := range dest {
		dest[i] = &discard
	}
	dest[0], dest[1] = &file, &pos
	if err := rows.Scan(dest...); err != nil {
		return gomysql.Position{}, err
	}
	return gomysql.Position{Name: file, Pos: pos}, nil
}

// resourcesWithoutCheckpoints lists the resources that have never completed a
// bootstrap: no stream cursor was persisted for them.
func resourcesWithoutCheckpoints(resources []string, cps map[string]filament.Checkpoint) []string {
	missing := make([]string, 0, len(resources))
	for _, resource := range resources {
		if cps == nil || cps[resource] == nil {
			missing = append(missing, resource)
		}
	}
	return missing
}

// prepare resolves the decoder and writer of every resource the bootstrap will
// read. It runs before the snapshot connection is taken, so the pool stays
// usable with max_conns=1 while the snapshot transaction is held.
func (r *cdcRun) prepare(ctx context.Context, s *Source, resources []string) error {
	if s.snapshotMode != filament.SnapshotNone {
		if err := s.requireInnoDB(ctx, s.db, resources); err != nil {
			return err
		}
	}
	for _, resource := range resources {
		if _, err := r.table(ctx, s, resource, -1); err != nil {
			return err
		}
	}
	return nil
}

// requireInnoDB rejects a bootstrap of any table on a non-transactional engine.
// A consistent snapshot pins a point in time only for InnoDB; a MyISAM table
// keeps changing under the scan, so its baseline could not be paired with the
// stream floor.
func (s *Source) requireInnoDB(ctx context.Context, q querier, resources []string) error {
	if len(resources) == 0 {
		return nil
	}
	args := make([]any, 1, len(resources)+1)
	args[0] = s.database
	for _, resource := range resources {
		args = append(args, resource)
	}
	placeholders := strings.Repeat("?,", len(resources)-1) + "?"
	rows, err := q.QueryContext(ctx, `SELECT TABLE_NAME, ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME IN (`+placeholders+`)`, args...) //nolint:gosec // only placeholders are concatenated
	if err != nil {
		return s.flavor.cdcErrorf("read table engines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	engines := make(map[string]string)
	for rows.Next() {
		var name string
		var eng sql.NullString
		if err := rows.Scan(&name, &eng); err != nil {
			return s.flavor.cdcErrorf("read table engines: %w", err)
		}
		engines[name] = eng.String
	}
	if err := rows.Err(); err != nil {
		return s.flavor.cdcErrorf("read table engines: %w", err)
	}
	for _, resource := range resources {
		name, _ := capturedName(s, engines, resource)
		if eng := engines[name]; !strings.EqualFold(eng, "InnoDB") {
			return s.flavor.cdcErrorf("%q uses the %s engine; the initial snapshot needs InnoDB (ALTER TABLE %s ENGINE=InnoDB, or leave it off the CDC pipeline)", resource, eng, quoteIdent(resource))
		}
	}
	return nil
}

// lockWait bounds how long the bootstrap waits for in-flight writers of its
// tables to commit before giving up on the cycle.
const lockWait = 10 * time.Second

// snapshotBootstrap reads each resource in full, sequentially, through one
// consistent-snapshot transaction, appending into the run's CDC writers.
//
// The stream floor and the snapshot's read view must agree on which
// transactions are in the baseline, and MySQL has no primitive that returns
// both at once. So the bootstrap tables are read-locked on a side session for
// the instant between the two: the lock waits for in-flight writers of those
// tables to commit and holds new ones off while captureFloor runs and the
// snapshot opens, then releases before the scan. Everything committed before
// the floor is in the snapshot; everything after arrives from the stream.
// Row limits do not apply — a partial baseline is worse than a long first cycle.
//
// Under SnapshotNone there is no baseline to pair with: the floor is captured
// without a lock or a scan, and the stream starts from there.
func (s *Source) snapshotBootstrap(ctx context.Context, run *cdcRun, resources []string, captureFloor func(context.Context) error) error {
	if s.snapshotMode == filament.SnapshotNone {
		return captureFloor(ctx)
	}
	unlock, err := s.lockTables(ctx, resources)
	if err != nil {
		return err
	}
	defer unlock()
	if err := captureFloor(ctx); err != nil {
		return err
	}
	return s.withSnapshotTx(ctx, func(ctx context.Context, q querier) error {
		unlock() // the read view is pinned; writers may resume
		for _, resource := range resources {
			t := run.tables[resource]
			w := snapshotWriter{t.writer}
			qualified := quoteIdent(s.database) + "." + quoteIdent(resource)
			var err error
			if len(t.dec.pks) == 0 {
				err = s.extractKeyless(ctx, w, q, resource, qualified, t.dec, 0)
			} else {
				var shards []keyShard
				shards, err = keyShardsFrom(resource, qualified, t.dec, keysetPlan{Shards: []checkpoint.KeysetShard{{}}})
				if err == nil {
					err = s.extractKeysetShard(ctx, w, q, shards[0], 0)
				}
			}
			if err != nil {
				return s.flavor.cdcErrorf("initial snapshot %q: %w", resource, err)
			}
		}
		return nil
	})
}

// lockTables takes READ locks on the tables in one dedicated session, opened
// outside the pool so a max_conns=1 pool stays free for the snapshot. The
// returned func releases the locks and the session; calling it twice is safe.
// LOCK TABLES cannot share a session with the snapshot: starting a transaction
// releases table locks held by that session.
func (s *Source) lockTables(ctx context.Context, tables []string) (func(), error) {
	lockDB, err := mysqlconnection.Open(ctx, s.conn)
	if err != nil {
		return nil, s.flavor.cdcErrorf("open lock session: %w", err)
	}
	lockDB.SetMaxOpenConns(1)
	conn, err := lockDB.Conn(ctx)
	if err != nil {
		_ = lockDB.Close()
		return nil, s.flavor.cdcErrorf("open lock session: %w", err)
	}
	var once sync.Once
	unlock := func() {
		once.Do(func() {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), "UNLOCK TABLES")
			_ = conn.Close()
			_ = lockDB.Close()
		})
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("SET SESSION lock_wait_timeout = %d", int(lockWait.Seconds()))); err != nil {
		unlock()
		return nil, s.flavor.cdcErrorf("lock session: %w", err)
	}
	locks := make([]string, len(tables))
	for i, table := range tables {
		locks[i] = quoteIdent(s.database) + "." + quoteIdent(table) + " READ"
	}
	if _, err := conn.ExecContext(ctx, "LOCK TABLES "+strings.Join(locks, ", ")); err != nil {
		unlock()
		return nil, s.flavor.cdcErrorf("lock %d table(s) for the initial snapshot (needs the LOCK TABLES privilege; waits up to %s for in-flight writers): %w", len(tables), lockWait, err)
	}
	return unlock, nil
}

// snapshotWriter feeds bootstrap rows into a CDC writer without the keyset
// cursor the full reader stamps on each row: a CDC resource resumes from its
// stream mark, never from a key.
type snapshotWriter struct{ arrowbatch.RowWriter }

func (w snapshotWriter) EndRow(rowmodel.Meta) error { return w.RowWriter.EndRow(rowmodel.Meta{}) }

// positionFloors decodes each resource's checkpointed file:pos cursor. A
// resource's floor is where its stream resumes; events at or below it were
// delivered by an earlier cycle.
func (f flavor) positionFloors(cps map[string]filament.Checkpoint) (map[string]gomysql.Position, error) {
	floors := make(map[string]gomysql.Position, len(cps))
	for resource, cp := range cps {
		if cp == nil {
			continue
		}
		cursor, _, ok := checkpoint.ParseStream(cp)
		if !ok {
			return nil, f.cdcErrorf("checkpoint for %q is not a stream cursor", resource)
		}
		pos, err := parsePos(cursor)
		if err != nil {
			return nil, f.cdcErrorf("checkpoint for %q: %w", resource, err)
		}
		floors[resource] = pos
	}
	return floors, nil
}

// oldestPosition picks the stream start: the lowest floor across the run's
// resources. Events between it and a newer floor are skipped per resource.
func oldestPosition(floors map[string]gomysql.Position) gomysql.Position {
	var out gomysql.Position
	found := false
	for _, pos := range floors {
		if !found || posCmp(pos, out) < 0 {
			out = pos
			found = true
		}
	}
	return out
}

// laterPosition returns the later of two positions.
func laterPosition(a, b gomysql.Position) gomysql.Position {
	if posCmp(b, a) > 0 {
		return b
	}
	return a
}

func posString(p gomysql.Position) string {
	return p.Name + ":" + strconv.FormatUint(uint64(p.Pos), 10)
}

func parsePos(s string) (gomysql.Position, error) {
	name, posStr, ok := strings.Cut(s, ":")
	if !ok {
		return gomysql.Position{}, fmt.Errorf("bad binlog position %q", s)
	}
	n, err := strconv.ParseUint(posStr, 10, 32)
	if err != nil {
		return gomysql.Position{}, fmt.Errorf("bad binlog position %q: %w", s, err)
	}
	return gomysql.Position{Name: name, Pos: uint32(n)}, nil
}

// posCmp orders binlog positions: by file (the numeric suffix increases across
// rotations, and the names are zero-padded so lexical order matches), then offset.
func posCmp(a, b gomysql.Position) int {
	if a.Name != b.Name {
		return strings.Compare(a.Name, b.Name)
	}
	switch {
	case a.Pos < b.Pos:
		return -1
	case a.Pos > b.Pos:
		return 1
	default:
		return 0
	}
}

// binlogConfig builds the replication client config from the connection settings
// captured at Configure.
func (s *Source) binlogConfig() replication.BinlogSyncerConfig {
	cfg := replication.BinlogSyncerConfig{
		ServerID:   s.serverID,
		Flavor:     s.flavor.name(),
		Host:       s.binlogHost,
		Port:       s.binlogPort,
		User:       s.binlogUser,
		Password:   s.binlogPass,
		TLSConfig:  s.binlogTLS,
		UseDecimal: true, // decimals as exact decimal values, not lossy float64
		// Timestamps render in UTC, matching the query path's pinned session zone.
		TimestampStringLocation: time.UTC,
	}
	if s.conn.Tunnel != nil {
		cfg.Dialer = s.conn.Tunnel.DialContext
	}
	return cfg
}
