package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

var _ filament.ResourcePlanningSource = (*Source)(nil)

// IsResourcePlanningError applies the same table boundary during planning and reads.
func (*Source) IsResourcePlanningError(err error) bool { return tableScoped(err) }

// IsolatesResourceFailures reports that a quarantined table stops alone: its
// readers return quietly on filament.ErrResourceQuarantined and the other
// tables keep reading.
func (*Source) IsolatesResourceFailures() bool { return true }

// columnError marks local schema checks without hiding catalog query failures.
type columnError struct{ error }

// tableScoped reports whether err concerns only the table being read, so the
// rest of the run can go on. Class 42 covers missing privileges and missing
// or changed relations and columns. Class 22 covers values one table's data
// cannot be cast or decoded from. Connection, resource and server errors stay
// fatal.
func tableScoped(err error) bool {
	var local *columnError
	if errors.As(err, &local) {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) < 2 {
		return false
	}
	switch pgErr.Code[:2] {
	case "42", "22":
		return true
	default:
		return false
	}
}

// contain decides what a table's failure does. A table the engine already
// quarantined stops quietly. A table-scoped failure is reported to the engine
// when the run isolates resource failures, and the caller moves on to the next
// table. Anything else is returned and stops the extraction.
func contain(ctx context.Context, sink arrowbatch.Inlet, table string, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return err
	}
	reporter, isolating := sink.(filament.ResourceFailureReporter)
	if !isolating {
		return err
	}
	if errors.Is(err, filament.ErrResourceQuarantined) {
		return nil
	}
	if !tableScoped(err) {
		return err
	}
	reporter.FailResource(table, err)
	return nil
}

// isolating reports whether the run isolates resource failures.
func isolating(sink arrowbatch.Inlet) bool {
	_, ok := sink.(filament.ResourceFailureReporter)
	return ok
}

// withSavepoint runs fn inside a savepoint of tx when isolate is set. A failed
// statement aborts a whole Postgres transaction, so without the savepoint one
// table's error would poison every table read after it in the shared snapshot.
func withSavepoint(ctx context.Context, tx pgx.Tx, isolate bool, fn func(querier) error) error {
	if !isolate {
		return fn(tx)
	}
	sp, err := tx.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(sp); err != nil {
		if rollbackErr := sp.Rollback(ctx); rollbackErr != nil {
			return rollbackErr
		}
		return err
	}
	return sp.Commit(ctx)
}

// containJob wraps one table's read job so its table-scoped failure does not
// cancel the other jobs.
func containJob(sink arrowbatch.Inlet, table string, job func(context.Context, querier) error) func(context.Context, querier) error {
	return func(ctx context.Context, q querier) error {
		return contain(ctx, sink, table, job(ctx, q))
	}
}
