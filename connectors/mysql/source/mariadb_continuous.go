package mysql

// The continuous stream over a MariaDB binlog. Its transactions are framed by
// GTID events, as for a bounded run, and its baseline windows are gated on a
// snapshot's own binlog position: MariaDB names a transaction in
// gtid_binlog_pos before readers see it, so that set cannot say what a
// snapshot holds.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/streamkit"
)

// checkMariaDBContinuousServer rejects a server whose binlog cannot carry a
// stream.
func (s *Source) checkMariaDBContinuousServer(ctx context.Context) error {
	if err := s.checkBinlog(ctx); err != nil {
		return err
	}
	var metadata string
	if err := s.db.QueryRowContext(ctx, "SELECT @@global.binlog_row_metadata").Scan(&metadata); err != nil {
		return s.flavor.continuousErrorf("read binlog settings: %w", err)
	}
	// Only FULL names a change's columns, which tells a change logged before a
	// column change from one after it.
	if !strings.EqualFold(metadata, "FULL") {
		return s.flavor.continuousErrorf("binlog_row_metadata is %s, want FULL; run SET GLOBAL binlog_row_metadata = FULL and set it in the server configuration", metadata)
	}
	return nil
}

// beginMariaDB starts the transaction e names. A stream never reconnects, so a
// transaction at or before the ones read has a sequence that went back.
func (s *binlogSession) beginMariaDB(ctx context.Context, e *replication.MariadbGTIDEvent) error {
	id := e.GTID.String()
	if s.inflight != "" {
		return s.flavor.continuousErrorf("transaction %s began inside %s", id, s.inflight)
	}
	txn, err := s.flavor.parseGTIDSet(id)
	if err != nil {
		return s.flavor.continuousErrorf("parse gtid %q: %w", id, err)
	}
	if s.committed.Contain(txn) {
		return s.flavor.continuousErrorf("GTID %s follows %q in the binlog, so its sequence went back and changes cannot be tracked; set gtid_strict_mode=ON and start a fresh stream", id, s.committed.String())
	}
	s.standalone = e.IsStandalone()
	s.held.reset()
	s.xa = e.Flags&mariadbPreparedXA != 0
	return s.start(ctx, id, txn)
}

// mariadbQuery handles a statement of a MariaDB transaction. A standalone
// transaction is that statement, and any other ends at its XID or XA prepare
// event, or at a COMMIT or ROLLBACK statement.
func (s *binlogSession) mariadbQuery(ctx context.Context, step streamkit.LogStep, e *replication.QueryEvent) (streamkit.LogStep, error) {
	q := strings.ToUpper(strings.TrimSpace(string(e.Query)))
	if err := s.held.statement(string(e.Query)); err != nil {
		return step, s.flavor.errorf("%w", err)
	}
	if strings.HasPrefix(q, "SAVEPOINT ") || strings.HasPrefix(q, "ROLLBACK TO ") {
		return step, nil
	}
	ends := q == "COMMIT" || q == "ROLLBACK"
	if !s.replaying && !ends {
		if err := s.source.refuseRowless(s.flavor.statementTokens(string(e.Query)), string(e.Schema), maps.Keys(s.tables)); err != nil {
			return step, err
		}
		if err := s.checkLayouts(ctx); err != nil {
			return step, err
		}
	}
	if !ends && !s.standalone {
		return step, nil
	}
	return s.deliver(ctx, step)
}

// inMariaDBSnapshot runs read in a snapshot that holds every transaction the
// stream has read, and returns the binlog position the snapshot was taken at.
// It waits for readers to see them, as long as that takes: a semi-synchronous
// commit waits for a replica or for its timeout.
func (s *binlogSession) inMariaDBSnapshot(ctx context.Context, table string, read func(querier) error) (gomysql.Position, error) {
	for {
		var at gomysql.Position
		var seen bool
		err := s.source.withSnapshotTx(ctx, func(ctx context.Context, q querier) error {
			var err error
			if at, err = snapshotPosition(ctx, q); err != nil {
				return s.flavor.continuousErrorf("read the snapshot position: %w", err)
			}
			if seen, err = s.sees(ctx, q, at); err != nil || !seen {
				return err
			}
			// A turn can run before the stream sees an ALTER. Hold the table's
			// metadata lock so its engine stays fixed from the check to the read.
			rows, err := q.QueryContext(ctx, "SELECT 1 FROM "+s.source.qualified(table)+" LIMIT 0")
			if err != nil {
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := s.source.requireInnoDB(ctx, q, []string{table}); err != nil {
				return err
			}
			return read(q)
		})
		if err != nil || seen {
			return at, err
		}
		select {
		case <-ctx.Done():
			return at, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// sees reports whether a snapshot taken at at holds every transaction the
// stream has read or has certified. A position known to hold them all bounds
// the later snapshots. Until one is known, the server names the transactions
// before at, which it reads from the binlog file.
func (s *binlogSession) sees(ctx context.Context, q querier, at gomysql.Position) (bool, error) {
	if s.covered.Name != "" {
		return at.Compare(s.covered) >= 0, nil
	}
	rows, err := q.QueryContext(ctx, "SELECT BINLOG_GTID_POS(?, ?)", at.Name, at.Pos)
	if err != nil {
		return false, s.flavor.continuousErrorf("read the snapshot's GTID position: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var raw sql.NullString
	if rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return false, s.flavor.continuousErrorf("read the snapshot's GTID position: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return false, s.flavor.continuousErrorf("read the snapshot's GTID position: %w", err)
	}
	if !raw.Valid {
		return false, s.flavor.continuousErrorf("the server has no GTID position at %s", at)
	}
	held, err := s.flavor.parseGTIDSet(raw.String)
	if err != nil {
		return false, s.flavor.continuousErrorf("parse GTID position %q: %w", raw.String, err)
	}
	need := s.committed.Clone()
	if s.delivered != nil {
		if err := s.flavor.mergeGTIDSet(need, s.delivered); err != nil {
			return false, s.flavor.continuousErrorf("fold the certified set: %w", err)
		}
	}
	if !held.Contain(need) {
		return false, nil
	}
	s.covered = at
	return true, nil
}

// snapshotPosition is where in the binlog the snapshot open on q was taken:
// it holds the transactions logged before there and none after.
func snapshotPosition(ctx context.Context, q querier) (gomysql.Position, error) {
	var at gomysql.Position
	rows, err := q.QueryContext(ctx, `SHOW SESSION STATUS LIKE 'binlog\_snapshot\_%'`)
	if err != nil {
		return at, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			return at, err
		}
		switch strings.ToLower(name) {
		case "binlog_snapshot_file":
			at.Name = value
		case "binlog_snapshot_position":
			pos, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				return at, fmt.Errorf("position %q: %w", value, err)
			}
			at.Pos = uint32(pos)
		}
	}
	if err := rows.Err(); err != nil {
		return at, err
	}
	if at.Name == "" {
		return at, errors.New("the server reports none")
	}
	return at, nil
}

// MariaDBPositionCodec and MariaDBBaselineCodec identify a MariaDB stream's
// position, the last sequence number of each replication domain, and its
// baseline cursors.
const (
	MariaDBPositionCodec = "mariadb.gtid.position"
	MariaDBBaselineCodec = "mariadb.baseline"
)

// NewMariaDBGTIDCodec orders a MariaDB stream's positions.
func NewMariaDBGTIDCodec() filament.PositionCodec { return GTIDCodec{flavor: flavorMariaDB} }
