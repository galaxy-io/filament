package mysql

import (
	"context"
	"errors"
	"fmt"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/mysql/internal/mariadb"
	"github.com/galaxy-io/filament/internal/sinkstate"
	"github.com/galaxy-io/filament/schema"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// IsolatesResources reports whether this session contains a failed resource.
// Every Apply lands in its own autocommit statement or its own transaction on
// a dedicated connection, and Commit publishes nothing, so one table's failure
// touches no other table. It is set in Open only when the run isolates.
func (t *Sink) IsolatesResources() bool { return t.isolate }

// AbortResource discards what a failed resource can still lose, exactly as a
// whole-run Abort would for that table. Writes are durable on Apply, so only a
// non-resumable replacement table is truncated. Append, upsert and merge
// effects are kept.
func (t *Sink) AbortResource(ctx context.Context, resource string) error {
	if !t.isolate || t.db == nil {
		return sinkstate.ErrState
	}
	tbl := t.tables[resource]
	if tbl == nil || t.modeFor(resource) != filament.WriteReplace || tbl.resumable {
		return nil
	}
	if _, err := t.db.ExecContext(ctx, "TRUNCATE "+tbl.qualified); err != nil {
		return fmt.Errorf("truncate %s: %w", resource, err)
	}
	return nil
}

// tableScopedWriteErrors are the MySQL errors and load warnings confined to
// the table being written: a missing privilege, table or column, a value the
// table rejects, or a violated constraint. Connection, lock, resource and
// server errors are absent on purpose, so they end the session.
var tableScopedWriteErrors = map[uint16]bool{
	1142: true, // ER_TABLEACCESS_DENIED_ERROR
	1143: true, // ER_COLUMNACCESS_DENIED_ERROR
	1146: true, // ER_NO_SUCH_TABLE
	1054: true, // ER_BAD_FIELD_ERROR
	1048: true, // ER_BAD_NULL_ERROR
	1062: true, // ER_DUP_ENTRY
	1264: true, // ER_WARN_DATA_OUT_OF_RANGE
	1265: true, // WARN_DATA_TRUNCATED
	1292: true, // ER_TRUNCATED_WRONG_VALUE
	1366: true, // ER_TRUNCATED_WRONG_VALUE_FOR_FIELD
	1406: true, // ER_DATA_TOO_LONG
	1451: true, // ER_ROW_IS_REFERENCED_2
	1452: true, // ER_NO_REFERENCED_ROW_2
	1690: true, // ER_DATA_OUT_OF_RANGE
	3140: true, // ER_INVALID_JSON_TEXT
	3819: true, // ER_CHECK_CONSTRAINT_VIOLATED
}

// tableScopedWriteError reports whether a server error or load warning is
// confined to the table being written. MariaDB reports a violated CHECK, which
// is also how it rejects invalid JSON, with a number of its own.
func (f flavor) tableScopedWriteError(number uint16) bool {
	return tableScopedWriteErrors[number] || f == flavorMariaDB && number == mariadb.ConstraintFailed
}

// loadWarning is the first warning a LOAD DATA statement left on its session.
// LOCAL INFILE implies IGNORE, so a rejected value or row surfaces here rather
// than as a statement error.
type loadWarning struct {
	level string
	code  uint16
	msg   string
}

func (w *loadWarning) Error() string { return fmt.Sprintf("%s %d: %s", w.level, w.code, w.msg) }

// rowsSkipped reports a LOAD DATA that landed fewer rows than it sent: the
// table skipped rows it rejected (a duplicate key, a failed CHECK).
type rowsSkipped struct{ msg string }

func (e *rowsSkipped) Error() string { return e.msg }

// tableScopedWrite reports whether a failed write concerns only its table.
// An unrecognized error is not table-scoped.
func (f flavor) tableScopedWrite(err error) bool {
	var block *schema.BlockError
	if errors.As(err, &block) {
		return true
	}
	var skipped *rowsSkipped
	if errors.As(err, &skipped) {
		return true
	}
	var warning *loadWarning
	if errors.As(err, &warning) {
		return f.tableScopedWriteError(warning.code)
	}
	var server *mysqldriver.MySQLError
	return errors.As(err, &server) && f.tableScopedWriteError(server.Number)
}

// settleApply records a failed Apply on an isolating session. A table-scoped
// failure blocks that resource only and is returned as a
// *filament.ResourceError; every other failure poisons the session.
func (t *Sink) settleApply(resource string, err error) error {
	if err == nil {
		return nil
	}
	var scoped *filament.ResourceError
	if errors.As(err, &scoped) || t.flavor.tableScopedWrite(err) {
		return t.lifecycle.FailResource(resource, err)
	}
	t.lifecycle.Fail(err)
	return err
}
