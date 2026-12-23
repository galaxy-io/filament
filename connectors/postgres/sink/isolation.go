package postgres

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/schema"
)

// tableScopedWrite reports whether a failed write concerns only its table:
// a missing privilege, table or column (class 42), a value the table rejects
// (class 22), a violated constraint (class 23), or a blocked schema change.
// Connection, pool, server and integrity failures end the session.
func tableScopedWrite(err error) bool {
	var block *schema.BlockError
	if errors.As(err, &block) {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) < 2 {
		return false
	}
	switch pgErr.Code[:2] {
	case "42", "22", "23":
		return true
	default:
		return false
	}
}

// settleApply records a failed Apply on the session. Under isolation a
// table-scoped failure blocks that resource only and is returned as a
// *filament.ResourceError; every other failure poisons the session.
func (t *Sink) settleApply(resource string, err error) error {
	if err == nil {
		return nil
	}
	var scoped *filament.ResourceError
	if t.isolate && (errors.As(err, &scoped) && scoped.Resource == resource || tableScopedWrite(err)) {
		return t.session.lifecycle.FailResource(resource, err)
	}
	t.session.lifecycle.Fail(err)
	return err
}
