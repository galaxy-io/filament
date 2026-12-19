package mysql

// Change capture from a MariaDB binlog. It differs from MySQL's in how a
// transaction is framed and named: a group starts with a GTID event that says
// how it ends, and a GTID set is a position, the last sequence number of each
// replication domain.

import (
	"context"
	"fmt"
	"strings"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"
)

// mariadbPreparedXA marks the GTID event of a prepared XA transaction's
// changes.
const mariadbPreparedXA = 0x40

// mergeMariaDBGTIDSet moves dst to the later sequence of each domain. The
// library's own Update replaces a domain's sequence even with an earlier one.
func mergeMariaDBGTIDSet(dst, src gomysql.GTIDSet) error {
	into, ok := dst.(*gomysql.MariadbGTIDSet)
	from, ok2 := src.(*gomysql.MariadbGTIDSet)
	if !ok || !ok2 {
		return fmt.Errorf("not MariaDB GTID sets: %T and %T", dst, src)
	}
	for domain, gtid := range from.Sets {
		if at, ok := into.Sets[domain]; !ok || gtid.SequenceNumber > at.SequenceNumber {
			into.Sets[domain] = gtid.Clone()
		}
	}
	return nil
}

// checkNotBehind fails when the server's binlog position no longer covers a
// checkpoint. A MariaDB position holds one sequence number per domain, so one
// that went back would read as nothing new, and its changes would be lost.
func checkNotBehind(checkpoint, server gomysql.GTIDSet) error {
	done, ok := checkpoint.(*gomysql.MariadbGTIDSet)
	at, ok2 := server.(*gomysql.MariadbGTIDSet)
	if !ok || !ok2 {
		return fmt.Errorf("not MariaDB GTID positions: %T and %T", checkpoint, server)
	}
	for domain, gtid := range done.Sets {
		now, ok := at.Sets[domain]
		if !ok || now.SequenceNumber < gtid.SequenceNumber || now.SequenceNumber == gtid.SequenceNumber && now.ServerID != gtid.ServerID {
			return fmt.Errorf("mariadb cdc: the server's binlog position %q does not cover the checkpoint %q; it is another server or a lagging replica, or its GTID sequence went back; point the connection at the server that has the checkpoint, or resync from a new position", server.String(), checkpoint.String())
		}
	}
	return nil
}

// beginMariaDB starts the event group e names.
func (g *gtidStream) beginMariaDB(run *cdcRun, e *replication.MariadbGTIDEvent) error {
	id := e.GTID.String()
	// The group being read comes again after a reconnect; anything else still
	// in flight ended without a marker.
	if id != g.inflight {
		if err := g.fold(); err != nil {
			return err
		}
	}
	set, err := gomysql.ParseMariadbGTIDSet(id)
	if err != nil {
		return fmt.Errorf("mariadb cdc: parse gtid %q: %w", id, err)
	}
	// A reconnect resumes one group back, so the last group folded may come
	// again. Any other group at or before the delivered position has a
	// sequence that went back.
	g.resent = g.committed.Contain(set)
	if g.resent && id != g.last {
		return fmt.Errorf("mariadb cdc: GTID %s follows %q in the binlog, so its sequence went back and changes cannot be tracked; set gtid_strict_mode=ON and resync from a new position", id, g.committed.String())
	}
	g.inflight, g.inflightSet, g.standalone = id, set, e.IsStandalone()
	g.captured = capturedRows{}
	run.xa = e.Flags&mariadbPreparedXA != 0
	return nil
}

// mariadbStatement reads a statement of the group. A standalone group is that
// statement, and any other ends at its XID or XA prepare event, or at a COMMIT
// or ROLLBACK statement.
func (g *gtidStream) mariadbStatement(s *Source, run *cdcRun, e *replication.QueryEvent) error {
	if table := g.captured.statement(string(e.Query)); table != "" {
		return g.flavor.errRolledBack(table)
	}
	if err := run.statement(s, e); err != nil {
		return err
	}
	if q := strings.ToUpper(strings.TrimSpace(string(e.Query))); g.standalone || q == "COMMIT" || q == "ROLLBACK" {
		return g.fold()
	}
	return nil
}

// checkBinlog refuses a server whose binlog cannot be read as row changes.
// MariaDB's default binlog_format is MIXED.
func (s *Source) checkBinlog(ctx context.Context) error {
	var enabled bool
	var format, image string
	if err := s.db.QueryRowContext(ctx, "SELECT @@global.log_bin, @@global.binlog_format, @@global.binlog_row_image").Scan(&enabled, &format, &image); err != nil {
		return fmt.Errorf("mariadb cdc: read binlog settings: %w", err)
	}
	switch {
	case !enabled:
		return fmt.Errorf("mariadb cdc: the binary log is off; start the server with --log-bin")
	case !strings.EqualFold(format, "ROW"):
		return fmt.Errorf("mariadb cdc: binlog_format is %s; set it to ROW in the server configuration and reconnect the writers", format)
	case !strings.EqualFold(image, "FULL"):
		return fmt.Errorf("mariadb cdc: binlog_row_image is %s; set it to FULL in the server configuration and reconnect the writers", image)
	}
	return nil
}

// checkCapturable refuses a table whose row events cannot be read whole.
func (s *Source) checkCapturable(ctx context.Context, table string, dec *rowDecoder) error {
	var kind string
	if err := s.db.QueryRowContext(ctx, "SELECT TABLE_TYPE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", s.database, table).Scan(&kind); err != nil {
		return fmt.Errorf("mariadb cdc: read the type of %q: %w", table, err)
	}
	if kind != "BASE TABLE" {
		return fmt.Errorf("mariadb cdc: %q is a %s table; change capture reads ordinary tables only", table, strings.ToLower(kind))
	}
	for _, f := range dec.schema.Fields {
		switch {
		// An enum or set has neither attribute, and its members may read like one.
		case strings.HasPrefix(f.Native, "enum(") || strings.HasPrefix(f.Native, "set("):
		// The attribute as MariaDB prints it.
		case strings.Contains(f.Native, "/*M!100301 COMPRESSED*/"):
			return fmt.Errorf("mariadb cdc: %q has the compressed column %q, which the binlog carries in a form that cannot be read; remove COMPRESSED from the column, or leave the table off the CDC pipeline", table, f.Name)
		case strings.Contains(f.Native, "mariadb-5.3"):
			return fmt.Errorf("mariadb cdc: %q has the column %q in the old temporal format, which the binlog carries in a form that cannot be read; set mysql56_temporal_format=ON and run ALTER TABLE %s FORCE", table, f.Name, quoteIdent(table))
		}
	}
	return nil
}

// checkAllCapturable checks every table before the binlog is read. Decoding a
// row the library cannot read fails without naming what to change.
func (s *Source) checkAllCapturable(ctx context.Context, tables []string) error {
	for _, table := range tables {
		dec, err := s.decoderFor(ctx, table)
		if err != nil {
			return s.flavor.cdcErrorf("columns %q: %w", table, err)
		}
		if err := s.checkCapturable(ctx, table, dec); err != nil {
			return err
		}
	}
	return nil
}

// decodeTracked decodes the rows of the tracked tables only. The library
// otherwise decodes every table's, and fails on one it cannot read whether or
// not the run wants it.
func (s *Source) decodeTracked(tracked map[string]bool) func(*replication.RowsEvent, []byte) error {
	return func(e *replication.RowsEvent, data []byte) error {
		pos, err := e.DecodeHeader(data)
		if err != nil {
			return err
		}
		if _, ok := capturedName(s, tracked, string(e.Table.Table)); !ok || !s.inDatabase(string(e.Table.Schema)) {
			return nil
		}
		return e.DecodeData(pos, data)
	}
}
