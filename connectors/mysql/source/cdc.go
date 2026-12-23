package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/replication"

	"github.com/galaxy-io/filament/arrowbatch"
)

// defaultServerID identifies this client in the replica topology; it must differ
// from the server's and any real replica's server_id. Override with "server_id".
const defaultServerID = 62347

func isWriteRows(t replication.EventType) bool {
	return t == replication.WRITE_ROWS_EVENTv0 || t == replication.WRITE_ROWS_EVENTv1 || t == replication.WRITE_ROWS_EVENTv2
}

func isDeleteRows(t replication.EventType) bool {
	return t == replication.DELETE_ROWS_EVENTv0 || t == replication.DELETE_ROWS_EVENTv1 || t == replication.DELETE_ROWS_EVENTv2
}

func isUpdateRows(t replication.EventType) bool {
	return t == replication.UPDATE_ROWS_EVENTv0 || t == replication.UPDATE_ROWS_EVENTv1 || t == replication.UPDATE_ROWS_EVENTv2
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

func errPartialImage(table string) error {
	return fmt.Errorf("mysql: %s has a change in the binlog that leaves out some of its columns, which would read as NULL; set binlog_row_image to FULL on the server and in every session that writes the table, then resync from a new position", table)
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

func errXA(table string) error {
	return fmt.Errorf("mysql: %s was changed in an XA transaction, which the binlog logs apart from its outcome; change the table outside XA transactions, then resync from a new position", table)
}

// rowless is a table whose rows a statement removed or replaced without row
// events, in the schema the statement names or else its default schema.
type rowless struct {
	db, table string
	// partition says a partition statement moved the rows, not a TRUNCATE.
	partition bool
}

// refuseRowless fails at a TRUNCATE or partition statement that moves the
// rows of one of tables, which the binlog does not carry. The binlog keeps the
// statement as it was written, so on a server whose table names ignore case
// it may name the table in another case.
func (s *Source) refuseRowless(ctx context.Context, tokens []string, schema string, tables iter.Seq[string]) error {
	if err := checkStatementFormat(tokens); err != nil {
		return err
	}
	moved := rowlessTables(tokens, schema)
	if len(moved) == 0 {
		return nil
	}
	var lowerCase int
	if err := s.db.QueryRowContext(ctx, "SELECT @@lower_case_table_names").Scan(&lowerCase); err != nil {
		return fmt.Errorf("mysql: read lower_case_table_names: %w", err)
	}
	same := func(a, b string) bool { return a == b || (lowerCase != 0 && strings.EqualFold(a, b)) }
	for _, t := range moved {
		if !same(t.db, s.database) {
			continue
		}
		for name := range tables {
			if same(name, t.table) {
				return t.err(name)
			}
		}
	}
	return nil
}

func (r rowless) err(table string) error {
	if r.partition {
		return fmt.Errorf("mysql: a partition statement moved rows of %s, which the binlog logs without the rows; resync from a new position", table)
	}
	return fmt.Errorf("mysql: %s was truncated, which the binlog logs as a statement without the rows it deleted; resync from a new position", table)
}

func errPartialJSON(table string) error {
	return fmt.Errorf("mysql: %s has a partial JSON update in the binlog, which cannot be read whole; set binlog_row_value_options to '' on the server and in every session that writes the table, then resync from a new position", table)
}

// checkRowValueOptions refuses a server that logs JSON updates as diffs.
// Servers before MySQL 8.0.3 have no such option.
func (s *Source) checkRowValueOptions(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SHOW GLOBAL VARIABLES LIKE 'binlog_row_value_options'")
	if err != nil {
		return fmt.Errorf("mysql: read binlog_row_value_options: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var name, value string
	for rows.Next() {
		if err := rows.Scan(&name, &value); err != nil {
			return fmt.Errorf("mysql: read binlog_row_value_options: %w", err)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("mysql: read binlog_row_value_options: %w", err)
	}
	if strings.Contains(strings.ToUpper(value), "PARTIAL_JSON") {
		return errors.New("mysql: binlog_row_value_options is PARTIAL_JSON, which logs JSON updates as diffs the binlog library cannot read whole; set it to ''")
	}
	return nil
}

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

// binlogEnd reads the server's current binlog write position. MySQL 8.2
// renamed the statement; try the new spelling first.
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

// binlogConfig builds the replication client config from the connection settings
// captured at Configure.
func (s *Source) binlogConfig() replication.BinlogSyncerConfig {
	cfg := replication.BinlogSyncerConfig{
		ServerID:   s.serverID,
		Flavor:     "mysql",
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

func (s *Source) gtidExecuted(ctx context.Context) (gomysql.GTIDSet, error) {
	var raw string
	if err := s.db.QueryRowContext(ctx, "SELECT @@global.gtid_executed").Scan(&raw); err != nil {
		return nil, fmt.Errorf("mysql cdc: read gtid_executed: %w", err)
	}
	set, err := gomysql.ParseMysqlGTIDSet(strings.ReplaceAll(raw, "\n", ""))
	if err != nil {
		return nil, fmt.Errorf("mysql cdc: parse gtid_executed %q: %w", raw, err)
	}
	return set, nil
}

func (s *Source) masterPosition(ctx context.Context) (gomysql.Position, error) {
	return binlogEnd(ctx, s.db)
}

// requireInnoDB rejects a bootstrap of any table on a non-transactional engine.
// A consistent snapshot pins a point in time only for InnoDB; a MyISAM table
// keeps changing under the scan, so its baseline could not be paired with the
// stream floor.
func (s *Source) requireInnoDB(ctx context.Context, resources []string) error {
	if len(resources) == 0 {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT TABLE_NAME, ENGINE FROM information_schema.TABLES WHERE TABLE_SCHEMA = ?`, s.database)
	if err != nil {
		return fmt.Errorf("mysql cdc: read table engines: %w", err)
	}
	defer func() { _ = rows.Close() }()
	engines := make(map[string]string)
	for rows.Next() {
		var name string
		var eng sql.NullString
		if err := rows.Scan(&name, &eng); err != nil {
			return fmt.Errorf("mysql cdc: read table engines: %w", err)
		}
		engines[name] = eng.String
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("mysql cdc: read table engines: %w", err)
	}
	for _, resource := range resources {
		if eng := engines[resource]; !strings.EqualFold(eng, "InnoDB") {
			return fmt.Errorf("mysql cdc: %q uses the %s engine; the initial snapshot needs InnoDB (ALTER TABLE %s ENGINE=InnoDB, or leave it off the CDC pipeline)", resource, eng, quoteIdent(resource))
		}
	}
	return nil
}
