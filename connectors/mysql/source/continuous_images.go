package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	mysqlconnection "github.com/galaxy-io/filament/connectors/mysql/internal/connection"
	"github.com/galaxy-io/filament/rowmodel"
)

// prepareImages runs before ownership and replay checks, which both compare
// the old and new keys. The driver represents skipped columns and NULLs as
// nil. Only its skip list tells us which assignments may be inherited.
func prepareImages(dec *rowDecoder, typ replication.EventType, e *replication.RowsEvent) error {
	names := e.Table.ColumnNameString()
	width := len(names)
	update := isUpdateRows(typ)
	if len(e.Rows) != len(e.SkippedColumns) || width != len(e.Table.ColumnType) || update && len(e.Rows)%2 != 0 {
		return errors.New("inconsistent partial row images")
	}
	if !update && !isDeleteRows(typ) {
		return errors.New("cannot inherit fields on insert")
	}
	keys := make([]int, len(dec.pks))
	for i, pk := range dec.pks {
		keys[i] = slices.Index(names, pk.name)
		if keys[i] < 0 {
			return fmt.Errorf("missing key column %q in partial image", pk.name)
		}
	}
	beforeMissing := make([]bool, width)
	for i, row := range e.Rows {
		if len(row) != width {
			return errors.New("partial row width differs from column metadata")
		}
		skipped := e.SkippedColumns[i]
		if update && i%2 == 0 {
			clear(beforeMissing)
		}
		for _, c := range skipped {
			if c < 0 || c >= width || row[c] != nil {
				return errors.New("invalid skipped column in partial image")
			}
			if update && i%2 == 0 {
				beforeMissing[c] = true
			}
		}
		if update && i%2 == 1 {
			before := e.Rows[i-1]
			var inherit []int
			for _, c := range skipped {
				if beforeMissing[c] {
					inherit = append(inherit, c)
				} else {
					row[c] = before[c]
				}
			}
			e.SkippedColumns[i] = inherit
			if len(inherit) > 0 && namedKey(dec, names, before) != namedKey(dec, names, row) {
				return errors.New("partial update changes the primary key; use binlog_row_image=FULL for key changes and start a fresh stream with an initial copy")
			}
		}
		for _, k := range keys {
			if row[k] == nil {
				return fmt.Errorf("missing primary key %q in partial image", names[k])
			}
		}
	}
	return nil
}

// snapshotField is already in the SQL representation expected by parse.
// In particular enum, set, bit and text values must bypass binlog conversion.
type snapshotField []byte

type (
	imageKey    struct{ table, key string }
	imageWindow struct {
		tx        *sql.Tx
		dedicated *sql.DB
		end       gomysql.Position
		touched   map[imageKey]bool // true while waiting for a covering delete
		missing   int
	}
)

func (s *binlogSession) HoldCut() bool { return s.repair != nil }

func (s *binlogSession) EndRead() {
	if w := s.repair; w != nil {
		s.repair = nil
		_ = w.tx.Rollback()
		if w.dedicated != nil {
			_ = w.dedicated.Close()
		}
	}
}

// Start a consistent read only after the current transaction is visible.
// The binlog can run ahead of engine commits under semi-sync replication.
func (s *binlogSession) startImageWindow(ctx context.Context) error {
	through := s.committed.Clone().(*gomysql.MysqlGTIDSet)
	if err := through.Update(s.inflight); err != nil {
		return err
	}
	executed, err := s.source.gtidExecuted(ctx)
	if err != nil {
		return err
	}
	if !executed.Contain(through) {
		if err := s.source.awaitExecuted(ctx, through); err != nil {
			return err
		}
	}
	w := &imageWindow{touched: map[imageKey]bool{}}
	db := s.source.db
	if db.Stats().MaxOpenConnections == 1 {
		// The decoder must still be able to check DDL while the read is pinned.
		w.dedicated, err = mysqlconnection.Open(ctx, s.source.conn)
		if err != nil {
			return err
		}
		db = w.dedicated
	}
	w.tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		if w.dedicated != nil {
			_ = w.dedicated.Close()
		}
		return err
	}
	s.repair = w
	return nil
}

// Only the copy and the uncertified restart prefix can lack a predecessor.
// A first lookup can see later writes, so keep reading through the binlog
// end observed after establishing the read view. Never move that fence.
func (s *binlogSession) reconcileImage(ctx context.Context, t *streamTable, owner *baselineTable, op rowmodel.Operation, row []any, missing []int) ([]int, bool, error) {
	seed := len(missing) > 0 && (owner != nil || t.repairThrough.Name != "" && (s.read.Name == "" || s.read.Compare(t.repairThrough) <= 0))
	if s.repair == nil {
		if !seed {
			return missing, false, nil
		}
		if err := s.startImageWindow(ctx); err != nil {
			return nil, false, err
		}
	}
	w := s.repair
	key := imageKey{t.dec.schema.Resource, t.dec.keyOf(row)}
	pending, seen := w.touched[key]
	if pending {
		switch op {
		case rowmodel.OpDelete:
			w.missing--
		case rowmodel.OpUpdate:
			return nil, true, nil
		default:
			return nil, false, fmt.Errorf("mysql continuous: %s inserted before expected delete", key.table)
		}
	}
	w.touched[key] = false
	if seen || !seed {
		return missing, false, nil
	}
	found, err := w.seed(ctx, s.source, t.dec, row, missing)
	if err != nil {
		return nil, false, fmt.Errorf("mysql continuous: recover %s partial update: %w", key.table, err)
	}
	if w.end.Name == "" {
		w.end, err = binlogEnd(ctx, w.tx)
		if err != nil {
			return nil, false, err
		}
	}
	if !found {
		w.touched[key] = true
		w.missing++
	}
	return nil, !found, nil
}

func (w *imageWindow) seed(ctx context.Context, src *Source, dec *rowDecoder, row []any, missing []int) (bool, error) {
	keys, err := dec.indexOf(pkNames(dec.pks))
	if err != nil {
		return false, err
	}
	conditions := make([]string, len(keys))
	args := make([]any, len(keys))
	for n, i := range keys {
		pk := dec.pks[n]
		conditions[n] = quoteIdent(pk.name) + " = ?"
		raw := valueBytes(row[i])
		if encode := dec.types[i].binlog; encode != nil {
			raw, err = encode(row[i])
			if err != nil {
				return false, err
			}
		}
		args[n] = pk.bindValue(pk.checkpointValue(raw))
	}
	columns := make([]string, len(missing))
	values := make([][]byte, len(missing))
	dest := make([]any, len(missing))
	for j, i := range missing {
		columns[j] = quoteIdent(dec.schema.Fields[i].Name)
		dest[j] = &values[j]
	}
	//nolint:gosec // All identifiers are quoted and key values are bound parameters.
	query := "SELECT " + strings.Join(columns, ",") + " FROM " + src.qualified(dec.schema.Resource) + " WHERE " + strings.Join(conditions, " AND ")
	rows, err := w.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return false, rows.Err()
	}
	if err := rows.Scan(dest...); err != nil {
		return false, err
	}
	if rows.Next() {
		return false, errors.New("ambiguous predecessor")
	}
	for j, i := range missing {
		if values[j] != nil {
			row[i] = snapshotField(values[j])
		}
	}
	return true, rows.Err()
}
