package mysql

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
	"github.com/google/uuid"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/stream"
	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/streamkit"
)

var _ filament.StreamSource = (*Source)(nil)

// OpenStream opens one binlog dump session that reads from the stream's
// certified GTID set. Only servers with gtid_mode=ON are supported: a GTID set
// names the same transactions on every server of a topology, so a stream
// survives a failover, where a binlog file and offset would not.
func (s *Source) OpenStream(ctx context.Context, opts filament.StreamOpenOpts) (_ filament.StreamSession, result error) {
	lifecycle, err := stream.NewSourceLifecycle(opts.Attempt, opts.CheckAuthority)
	if err != nil {
		return nil, err
	}
	if s.db == nil || len(opts.Resources) == 0 {
		return nil, errors.New("mysql continuous: configured source and resources required")
	}
	if s.snapshotMode != filament.SnapshotNone && s.snapshotMode != filament.SnapshotInitial {
		return nil, errors.New("mysql continuous: unsupported snapshot mode")
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	if err := s.checkContinuousServer(ctx); err != nil {
		return nil, err
	}
	tracked, err := s.streamTables(ctx, opts.Resources)
	if err != nil {
		return nil, err
	}
	domain := filament.DomainKey{Domain: "mysql:" + opts.Attempt.StreamID, Incarnation: s.database}
	positions, _, err := streamkit.SplitBaselineCursors(domain, BaselineCodec, opts.CommittedPositions)
	if err != nil {
		return nil, err
	}
	start, err := s.resumeSet(ctx, domain, positions)
	if err != nil {
		return nil, err
	}
	head, err := s.gtidExecuted(ctx)
	if err != nil {
		return nil, err
	}
	if err := lifecycle.CheckAuthority(ctx); err != nil {
		return nil, err
	}
	syncer := replication.NewBinlogSyncer(s.binlogConfig())
	defer func() {
		if result != nil {
			syncer.Close()
		}
	}()
	// The syncer advances the set it is given as it reads.
	streamer, err := syncer.StartSyncGTID(start.Clone())
	if err != nil {
		return nil, fmt.Errorf("mysql continuous: start binlog at %q: %w", start.String(), err)
	}
	session := &binlogSession{domain: domain, source: s, committed: start, tables: tracked}
	return streamkit.NewLogSession(ctx, streamkit.LogSessionOptions[*replication.BinlogEvent]{
		Fresh: len(positions) == 0,
		Name:  "mysql continuous", Domain: domain, Codec: GTIDCodec{},
		Start: gtidPosition(start), Confirmed: gtidPosition(start),
		Lifecycle: lifecycle, CheckAuthority: opts.CheckAuthority,
		Transport: &binlogTransport{syncer: syncer, streamer: streamer}, Decoder: session,
		Activated: streamkit.PendingMembers(opts),
		// A server sends nothing while it writes a large transaction.
		Head: gtidPosition(head), Polled: true,
		CurrentHead: func(ctx context.Context) (filament.Position, error) {
			now, err := s.gtidExecuted(ctx)
			if err != nil {
				return filament.Position{}, err
			}
			return gtidPosition(now), nil
		},
	})
}

// checkContinuousServer rejects a server whose binlog cannot carry a stream.
func (s *Source) checkContinuousServer(ctx context.Context) error {
	var gtid, format, image string
	if err := s.db.QueryRowContext(ctx, "SELECT @@gtid_mode, @@binlog_format, @@binlog_row_image").Scan(&gtid, &format, &image); err != nil {
		return fmt.Errorf("mysql continuous: read binlog settings: %w", err)
	}
	switch {
	case !strings.EqualFold(gtid, "ON"):
		return fmt.Errorf("mysql continuous: gtid_mode is %s, want ON", gtid)
	case !strings.EqualFold(format, "ROW"):
		return fmt.Errorf("mysql continuous: binlog_format is %s, want ROW", format)
	case !strings.EqualFold(image, "FULL"):
		return fmt.Errorf("mysql continuous: binlog_row_image is %s, want FULL", image)
	}
	return nil
}

// streamTables loads each streamed table's decoder. Each must have a key.
func (s *Source) streamTables(ctx context.Context, resources []string) (map[string]*streamTable, error) {
	tables := make(map[string]*streamTable, len(resources))
	for _, resource := range resources {
		if _, exists := tables[resource]; exists {
			return nil, errors.New("mysql continuous: duplicate resource")
		}
		dec, err := s.decoderFor(ctx, resource)
		if err != nil {
			return nil, fmt.Errorf("mysql continuous: columns of %s: %w", resource, err)
		}
		if len(dec.pks) == 0 {
			return nil, fmt.Errorf("mysql continuous: %s requires a primary key", resource)
		}
		tables[resource] = &streamTable{dec: dec}
	}
	return tables, nil
}

// resumeSet is where the binlog is read from: the certified set, or what the
// server has executed for a stream with nothing certified. The binlog must
// still hold every transaction the certified set lacks.
func (s *Source) resumeSet(ctx context.Context, domain filament.DomainKey, positions filament.DomainPositions) (*gomysql.MysqlGTIDSet, error) {
	executed, err := s.gtidExecuted(ctx)
	if err != nil {
		return nil, err
	}
	if len(positions) == 0 {
		return executed.(*gomysql.MysqlGTIDSet), nil
	}
	var start *gomysql.MysqlGTIDSet
	for d, p := range positions {
		if d != domain {
			return nil, filament.ErrPositionIncomparable
		}
		if start, err = parsePosition(p); err != nil {
			return nil, err
		}
	}
	if !executed.Contain(start) {
		return nil, fmt.Errorf("mysql continuous: certified position %q holds transactions the server has not executed", start.String())
	}
	var raw string
	if err := s.db.QueryRowContext(ctx, "SELECT @@global.gtid_purged").Scan(&raw); err != nil {
		return nil, fmt.Errorf("mysql continuous: read gtid_purged: %w", err)
	}
	purged, err := gomysql.ParseMysqlGTIDSet(strings.ReplaceAll(raw, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("mysql continuous: parse gtid_purged %q: %w", raw, err)
	}
	if !start.Contain(purged) {
		return nil, fmt.Errorf("mysql continuous: the binlog no longer holds transactions after %q; resync the stream", start.String())
	}
	return start, nil
}

// streamTable is one streamed table's decoder and the writer its rows go to.
type streamTable struct {
	dec    *rowDecoder
	writer arrowbatch.RowWriter
}

// binlogSession decodes binlog events for a streamkit.LogSession. Only the
// session's reader calls it.
type binlogSession struct {
	domain filament.DomainKey
	source *Source
	tables map[string]*streamTable
	// committed is every transaction read through. inflight is the GTID of the
	// transaction being read, empty between transactions.
	committed *gomysql.MysqlGTIDSet
	inflight  string
	out       filament.StreamRecordSink
	seq       uint64
}

var _ streamkit.LogDecoder[*replication.BinlogEvent] = (*binlogSession)(nil)

// InTransaction reports a transaction whose GTID was read and whose commit was
// not.
func (s *binlogSession) InTransaction() bool { return s.inflight != "" }

// Decode applies one binlog event.
func (s *binlogSession) Decode(ctx context.Context, out filament.StreamRecordSink, ev *replication.BinlogEvent) (streamkit.LogStep, error) {
	s.out = out
	step := streamkit.LogStep{Bytes: int64(ev.Header.EventSize)}
	switch e := ev.Event.(type) {
	case *replication.GTIDEvent:
		return step, s.begin(ctx, e)
	case *replication.RowsEvent:
		rows, err := s.rows(ev.Header.EventType, e)
		step.Rows = rows
		return step, err
	case *replication.XIDEvent:
		at, err := s.commit(ctx)
		step.Completed = at
		return step, err
	case *replication.QueryEvent:
		return s.query(ctx, step, e)
	}
	return step, nil
}

func (s *binlogSession) begin(ctx context.Context, e *replication.GTIDEvent) error {
	if s.inflight != "" {
		return fmt.Errorf("mysql continuous: transaction %s began inside %s", gtidOf(e), s.inflight)
	}
	sid, err := uuid.FromBytes(e.SID)
	if err != nil {
		return fmt.Errorf("mysql continuous: gtid source id: %w", err)
	}
	s.inflight = fmt.Sprintf("%s:%d", sid, e.GNO)
	at, err := s.after()
	if err != nil {
		return err
	}
	return s.out.Control(ctx, filament.Control{Kind: filament.TxnBegin, Domain: s.domain, Position: at, TxnID: s.inflight})
}

// query handles a statement event. BEGIN and savepoints sit inside a
// transaction. COMMIT ends one on a table without transactions. Anything else
// is DDL, which is a transaction of its own.
func (s *binlogSession) query(ctx context.Context, step streamkit.LogStep, e *replication.QueryEvent) (streamkit.LogStep, error) {
	q := strings.ToUpper(strings.TrimSpace(string(e.Query)))
	switch {
	case q == "BEGIN", strings.HasPrefix(q, "SAVEPOINT "), strings.HasPrefix(q, "ROLLBACK TO "):
		return step, nil
	case q == "COMMIT":
	default:
		if err := s.checkLayouts(ctx, string(e.Schema)); err != nil {
			return step, err
		}
	}
	at, err := s.commit(ctx)
	step.Completed = at
	return step, err
}

// checkLayouts fails the session once a statement changed a streamed table's
// columns. The session that follows reads them again.
func (s *binlogSession) checkLayouts(ctx context.Context, schema string) error {
	if schema != "" && schema != s.source.database {
		return nil
	}
	for name, t := range s.tables {
		dec, err := s.source.decoderFor(ctx, name)
		if err != nil {
			return fmt.Errorf("mysql continuous: columns of %s: %w", name, err)
		}
		if !reflect.DeepEqual(dec.schema, t.dec.schema) {
			return fmt.Errorf("mysql continuous: %s changed during the session", name)
		}
	}
	return nil
}

// commit ends the transaction being read and reports the position after it.
func (s *binlogSession) commit(ctx context.Context) (filament.Position, error) {
	if s.inflight == "" {
		return filament.Position{}, errors.New("mysql continuous: commit without a transaction")
	}
	at, err := s.after()
	if err != nil {
		return filament.Position{}, err
	}
	if err := s.out.Control(ctx, filament.Control{Kind: filament.TxnEnd, Domain: s.domain, Position: at, TxnID: s.inflight}); err != nil {
		return filament.Position{}, err
	}
	if err := s.committed.Update(s.inflight); err != nil {
		return filament.Position{}, fmt.Errorf("mysql continuous: fold %s: %w", s.inflight, err)
	}
	s.inflight = ""
	return at, nil
}

// after is the position once the transaction being read commits.
func (s *binlogSession) after() (filament.Position, error) {
	next := s.committed.Clone()
	if err := next.Update(s.inflight); err != nil {
		return filament.Position{}, fmt.Errorf("mysql continuous: fold %s: %w", s.inflight, err)
	}
	return gtidPosition(next), nil
}

// rows appends a rows event of a streamed table.
func (s *binlogSession) rows(typ replication.EventType, e *replication.RowsEvent) (int, error) {
	if string(e.Table.Schema) != s.source.database {
		return 0, nil
	}
	name := string(e.Table.Table)
	t, ok := s.tables[name]
	if !ok {
		return 0, nil
	}
	if s.inflight == "" {
		return 0, fmt.Errorf("mysql continuous: rows of %s outside a transaction", name)
	}
	if got := len(e.Table.ColumnType); got != len(t.dec.types) {
		return 0, fmt.Errorf("mysql continuous: a change to %s has %d columns, want %d; resync the table", name, got, len(t.dec.types))
	}
	w, err := s.writer(name, t)
	if err != nil {
		return 0, err
	}
	at, err := s.after()
	if err != nil {
		return 0, err
	}
	return appendChanges(t.dec, typ, e.Rows, func(op rowmodel.Operation, row []any) error {
		if err := t.dec.appendBinlogRow(w, row); err != nil {
			return fmt.Errorf("mysql continuous: %s row: %w", name, err)
		}
		s.seq++
		return w.EndRow(rowmodel.Meta{Op: op, LSN: string(at.Value), Seq: s.seq})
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
func appendChanges(dec *rowDecoder, typ replication.EventType, rows [][]any, push func(rowmodel.Operation, []any) error) (int, error) {
	n := 0
	switch {
	case isWriteRows(typ), isDeleteRows(typ):
		op := rowmodel.OpInsert
		if isDeleteRows(typ) {
			op = rowmodel.OpDelete
		}
		for _, row := range rows {
			if err := push(op, row); err != nil {
				return n, err
			}
			n++
		}
	case isUpdateRows(typ):
		for i := 0; i+1 < len(rows); i += 2 {
			before, after := rows[i], rows[i+1]
			if dec.keyOf(before) != dec.keyOf(after) {
				if err := push(rowmodel.OpDelete, before); err != nil {
					return n, err
				}
				n++
				if err := push(rowmodel.OpInsert, after); err != nil {
					return n, err
				}
				n++
				continue
			}
			if err := push(rowmodel.OpUpdate, after); err != nil {
				return n, err
			}
			n++
		}
	}
	return n, nil
}

func gtidOf(e *replication.GTIDEvent) string {
	sid, err := uuid.FromBytes(e.SID)
	if err != nil {
		return fmt.Sprintf("?:%d", e.GNO)
	}
	return fmt.Sprintf("%s:%d", sid, e.GNO)
}
