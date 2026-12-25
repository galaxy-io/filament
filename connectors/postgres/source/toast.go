package postgres

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
)

// A window may never copy a row changed before its block is scanned.
// Seed omitted fields on the first change of each key from a single short
// snapshot. That snapshot can see later versions, so the merge must include
// their writes or deletes. The insert position taken after the snapshot
// bounds the wait even if xmin names a subtransaction that pgoutput never
// names directly. Never move that fence as WAL arrives.
type toastWindow struct {
	snap    *snapshot
	through pglogrepl.LSN
	touched map[toastKey]bool // true if missing in the snapshot and still owed a delete
	missing int
	writers map[uint32]struct{}
	// catalog is the connection catalog reads take while the repair holds
	// the snapshot, opened on first use.
	catalog *pgx.Conn
}

type toastKey struct {
	table string
	key   string
}

// HoldCut keeps the entire reconciliation in one merge, even when the
// ordinary row, byte or time boundary falls between its transactions.
func (s *walSession) HoldCut() bool { return s.repair != nil }

// EndRead also runs on cancellation or a transport failure between events.
func (s *walSession) EndRead() {
	if s.repair != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s.repair.snap.close(cleanup)
		if s.repair.catalog != nil {
			_ = s.repair.catalog.Close(cleanup)
		}
		s.repair = nil
	}
}

func (s *walSession) finishRepair(through pglogrepl.LSN) error {
	if s.repair == nil || s.InTransaction() || through == 0 {
		return nil
	}
	// Only a completed transaction discharges its writer. A keepalive
	// advances the fence but never stands in for an actual delete.
	if through < s.repair.through && (s.repair.missing > 0 || len(s.repair.writers) > 0) {
		return nil
	}
	defer s.EndRead()
	if s.repair.missing != 0 {
		return fmt.Errorf("postgres continuous: %d missing TOAST predecessors without corresponding deletes through %s", s.repair.missing, s.repair.through)
	}
	return nil
}

func insertLSN(ctx context.Context, q rowQuerier) (pglogrepl.LSN, error) {
	var raw string
	if err := q.QueryRow(ctx, "SELECT pg_current_wal_insert_lsn()::text").Scan(&raw); err != nil {
		return 0, fmt.Errorf("postgres continuous: read WAL insert position: %w", err)
	}
	return pglogrepl.ParseLSN(raw)
}

// Logical decoding can precede commit visibility. In particular, the first
// partial may follow a complete assignment in the very same transaction.
func (s *walSession) startRepair(ctx context.Context) error {
	snap, _, err := s.source.snapshotSeeing(ctx, []uint32{s.decoder.xid})
	if err != nil {
		return err
	}
	through, err := insertLSN(ctx, snap.tx)
	if err != nil {
		snap.close(context.WithoutCancel(ctx))
		return err
	}
	s.repair = &toastWindow{
		snap: snap, through: through,
		touched: map[toastKey]bool{}, writers: map[uint32]struct{}{},
	}
	return nil
}

// reconcileToast returns covered for an update that must be folded into
// a pending delete. Its transaction controls and WAL position still flow.
func (s *walSession) reconcileToast(ctx context.Context, msg pglogrepl.Message, start pglogrepl.LSN) (bool, error) {
	r := s.decoder
	if len(r.partialUpdates) == 0 || !r.inTxn {
		return false, nil
	}
	var id uint32
	var tuple, old *pglogrepl.TupleData
	var update, deleted, fullOld bool
	switch m := msg.(type) {
	case *pglogrepl.UpdateMessage:
		id, tuple, old, update = m.RelationID, m.NewTuple, m.OldTuple, true
		fullOld = m.OldTupleType == pglogrepl.UpdateMessageTupleTypeOld
	case *pglogrepl.DeleteMessage:
		id, tuple, deleted = m.RelationID, m.OldTuple, true
	case *pglogrepl.InsertMessage:
		id, tuple = m.RelationID, m.Tuple
	default:
		return false, nil
	}
	rel, ok := r.relation(id)
	// A relation whose layout or identity the decoder refuses, and an old row
	// that lacks its key, go to the decoder. It fails such a change past the
	// floor with the reason and the fix, so a repair never absorbs one.
	prior := old
	if deleted {
		prior = tuple
	}
	if !ok || rel.drift != nil || rel.identity != nil || rel.missingKey(prior) >= 0 {
		return false, nil
	}
	name := rel.message.RelationName
	t := r.tracked[name]
	if !r.partialUpdates[name] || t.anchorID == "" || !r.pastFloor(name, r.floorPosition(start)) {
		return false, nil
	}
	// A batch-durable SQL sink can already have applied a later delete.
	// Repair the uncertain prefix as well as the original copy interval.
	through := t.copyThrough
	if r.retains[name] {
		through = max(through, s.replayThrough)
	}
	if through == 0 || (s.repair == nil && (!update || r.commitLSN >= through)) {
		return false, nil
	}
	if err := rel.complete(tuple); err != nil {
		return false, err
	}
	var fields []int
	if update && r.commitLSN < through {
		fields = rel.omittedToast(tuple, old, fullOld)
	}
	if s.repair == nil && len(fields) == 0 {
		return false, nil
	}
	return s.repairToastRow(ctx, rel, tuple, old, fields, start, update, deleted)
}

func (rel *cdcRelation) omittedToast(tuple, old *pglogrepl.TupleData, fullOld bool) []int {
	var fields []int

	for _, i := range rel.cols {
		if i >= 0 && tuple.Columns[i].DataType == pglogrepl.TupleDataTypeToast && !slices.Contains(rel.keys, i) {
			if !fullOld || !materialized(old, i) {
				fields = append(fields, i)
			}
		}
	}

	return fields
}

func (s *walSession) repairToastRow(ctx context.Context, rel *cdcRelation, tuple, old *pglogrepl.TupleData, fields []int, start pglogrepl.LSN, update, deleted bool) (bool, error) {
	r := s.decoder
	name := rel.message.RelationName
	keys, err := rel.keyOf(tuple)
	if err != nil {
		return false, err
	}
	if old != nil {
		prior, err := rel.keyOf(old)
		if err != nil {
			return false, err
		}
		if !slices.Equal(prior, keys) {
			// Keep the decoder's rejection of incomplete key moves. A complete
			// move cancels a pending predecessor at the old key.
			if len(fields) > 0 {
				return false, rel.missingToast(fields[0], start)
			}
			if s.repair != nil {
				s.repair.touch(toastKey{name, strings.Join(prior, "\x00")}, true)
			}
		}
	}
	if s.repair == nil {
		if err := s.startRepair(ctx); err != nil {
			return false, fmt.Errorf("postgres continuous: start TOAST window: %w", err)
		}
	}
	// pgoutput text fields cannot contain zero bytes.
	key := toastKey{name, strings.Join(keys, "\x00")}
	if s.repair.touch(key, deleted) {
		// Do not send an orphan patch to a sink that can commit it before
		// the covering delete. No cut can pass until the delete is decoded.
		return r.retains[name] && update && s.repair.touched[key], nil
	}
	if len(fields) == 0 {
		return false, nil
	}
	found, err := s.repair.seed(ctx, rel, tuple, keys, fields)
	if err != nil {
		return false, fmt.Errorf("postgres continuous: reconcile %s.%s at %s: %w", r.schema, name, start, err)
	}
	if !found {
		s.repair.touched[key] = true
		s.repair.missing++
		return r.retains[name], nil
	}
	return false, nil
}

// touch reports prior assignments in this window. Never seed over them.
func (w *toastWindow) touch(key toastKey, deleted bool) bool {
	missing, seen := w.touched[key]
	if missing && deleted {
		w.missing--
	}
	w.touched[key] = missing && !deleted
	return seen
}

// seed projects only missing fields, in pgoutput's text representation.
func (w *toastWindow) seed(ctx context.Context, rel *cdcRelation, tuple *pglogrepl.TupleData, keys []string, fields []int) (bool, error) {
	m := rel.message
	columns := make([]string, len(fields))
	for n, i := range fields {
		columns[n] = pgx.Identifier{m.Columns[i].Name}.Sanitize()
	}
	conditions := make([]string, len(keys))
	args := make([]any, 2, 2+len(rel.keys))
	args[0], args[1] = pgx.QueryExecModeExec, pgx.QueryResultFormats{pgx.TextFormatCode}
	for n, i := range rel.keys {
		conditions[n] = pgx.Identifier{m.Columns[i].Name}.Sanitize() + " = $" + strconv.Itoa(n+1)
		args = append(args, keys[n])
	}
	query := "SELECT xmin::text, " + strings.Join(columns, ",") + " FROM " + pgx.Identifier{m.Namespace, m.RelationName}.Sanitize() + " WHERE " + strings.Join(conditions, " AND ")
	rows, err := w.snap.tx.Query(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	raw := rows.RawValues()
	xid, err := strconv.ParseUint(string(raw[0]), 10, 32)
	if err != nil {
		return false, fmt.Errorf("invalid snapshot xmin: %w", err)
	}
	w.writers[uint32(xid)] = struct{}{}
	for n, data := range raw[1:] {
		i := fields[n]
		if rows.FieldDescriptions()[n+1].DataTypeOID != m.Columns[i].DataType {
			return false, fmt.Errorf("column %q changed type", m.Columns[i].Name)
		}
		col := tuple.Columns[i]
		if data == nil {
			col.DataType = pglogrepl.TupleDataTypeNull
			continue
		}
		col.DataType = pglogrepl.TupleDataTypeText
		col.Data = bytes.Clone(data)
	}
	if rows.Next() {
		return false, fmt.Errorf("ambiguous TOAST predecessor")
	}
	return true, rows.Err()
}
