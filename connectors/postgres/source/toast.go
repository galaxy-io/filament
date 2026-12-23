package postgres

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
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
	if !ok || rel.drift != nil {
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
	keys, err := rel.keyOf(tuple, old, start)
	if err != nil {
		return false, err
	}
	if old != nil {
		prior, err := rel.keyOf(old, nil, start)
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

// toastRisk is a table whose updates can arrive without the value of one of
// the columns the stream reads. partitions names the leaves at risk when the
// table is partitioned, since each leaf has an identity of its own, as a
// partition selection names them.
type toastRisk struct {
	table      string
	columns    []string
	partitions []string
}

// warnTOASTRisks logs each streamed table an ordinary update can stop the
// stream on, before one does. It only advises: most such tables never see that
// update, so neither a risk nor a failed check stops the run.
func (s *Source) warnTOASTRisks(ctx context.Context, resources []string) {
	risks, err := s.toastRisks(ctx, resources)
	if err != nil {
		slog.WarnContext(ctx, "Postgres TOAST check failed", "component", "postgres", "event.name", "postgres.cdc.toast_check_failed", "error", err)
		return
	}
	for _, risk := range risks {
		attrs := []any{"component", "postgres", "event.name", "postgres.cdc.toast_risk", "schema", s.schema, "table", risk.table, "columns", risk.columns}
		if len(risk.partitions) > 0 {
			attrs = append(attrs, "partitions", risk.partitions)
		}
		slog.WarnContext(ctx, "Postgres CDC stops on an update that leaves a large value in these columns unchanged; set REPLICA IDENTITY FULL on the table, or on each listed partition of a partitioned table, or leave the columns out of the pipeline", attrs...)
	}
}

// toastRisks finds the tables, by name, with a selected column whose unchanged
// value an update may not log. PostgreSQL leaves out only values stored out of
// line, which needs a TOAST table and a column that may use it. The old row
// supplies them under REPLICA IDENTITY FULL, and for the key columns of any
// other identity. The INCLUDE columns of the identity index are not logged.
// Each leaf partition has an identity of its own, which its parent does not set.
func (s *Source) toastRisks(ctx context.Context, resources []string) ([]toastRisk, error) {
	rows, err := s.pool.Query(ctx, `SELECT c.relname::text, c.relkind = 'p', l.oid, ln.nspname::text, l.relname::text, a.attname::text
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		CROSS JOIN LATERAL (
			SELECT c.oid AS relid WHERE c.relkind <> 'p'
			UNION ALL
			SELECT t.relid FROM pg_partition_tree(c.oid) t WHERE c.relkind = 'p' AND t.isleaf
		) heap
		JOIN pg_class l ON l.oid = heap.relid
		JOIN pg_namespace ln ON ln.oid = l.relnamespace
		JOIN pg_attribute a ON a.attrelid = l.oid AND a.attnum > 0 AND NOT a.attisdropped
		WHERE n.nspname = $1 AND c.relname = ANY($2::text[])
			AND l.relreplident <> 'f' AND l.reltoastrelid <> 0
			AND a.attlen = -1 AND a.attstorage <> 'p'
			AND NOT EXISTS (
				SELECT 1 FROM pg_index i
				WHERE i.indrelid = l.oid AND a.attnum = ANY(i.indkey[0:i.indnkeyatts - 1])
					AND (l.relreplident = 'd' AND i.indisprimary OR l.relreplident = 'i' AND i.indisreplident))
		ORDER BY c.relname, ln.nspname, l.relname, a.attname`, s.schema, resources)
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: find unchanged TOAST risks: %w", err)
	}
	var risks []toastRisk
	var table, schema, leaf, column string
	var partitioned bool
	// Rows come grouped by table and then by leaf, so a leaf is listed once,
	// by the first of its rows kept, and leaves that share a name in different
	// schemas are each listed.
	var leafID, listed uint32
	_, err = pgx.ForEachRow(rows, []any{&table, &partitioned, &leafID, &schema, &leaf, &column}, func() error {
		if selected, ok := s.selected[table]; ok && !slices.Contains(selected, column) {
			return nil
		}
		if len(risks) == 0 || risks[len(risks)-1].table != table {
			risks = append(risks, toastRisk{table: table})
			listed = 0
		}
		risk := &risks[len(risks)-1]
		if !slices.Contains(risk.columns, column) {
			risk.columns = append(risk.columns, column)
		}
		if partitioned && leafID != listed {
			risk.partitions = append(risk.partitions, s.leafName(schema, leaf))
			listed = leafID
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("postgres cdc: find unchanged TOAST risks: %w", err)
	}
	for i := range risks {
		slices.Sort(risks[i].columns)
	}
	return risks, nil
}
