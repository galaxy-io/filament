package mysql

import (
	"context"
	"errors"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

var _ filament.ResourcePlanningSource = (*Source)(nil)

// IsResourcePlanningError applies the same table boundary during planning and reads.
func (*Source) IsResourcePlanningError(err error) bool { return tableScoped(err) }

// IsolatesResourceFailures reports that a quarantined table stops alone: its
// readers return quietly on filament.ErrResourceQuarantined and the other
// tables keep reading.
//
// No snapshot transaction is shared across tables or shards. Every read job
// opens its own connection and consistent-snapshot transaction (withSnapshotTx),
// so one table's failed statement cannot affect another table's reads. None of
// the errors classified below roll back an InnoDB transaction either; only
// deadlocks and lock wait timeouts do, and those stay fatal.
func (*Source) IsolatesResourceFailures() bool { return true }

// tableError marks a failure the connector itself detected that concerns only
// one table: a value its decoder cannot parse, a key column the live table no
// longer has, or a table invisible to this user.
type tableError struct{ err error }

func (e *tableError) Error() string { return e.err.Error() }
func (e *tableError) Unwrap() error { return e.err }

// tableScopedErrors are the MySQL server errors confined to the statement's
// table: missing privileges on it or its columns, a missing table or column,
// an invalid view, and values one table's data cannot be evaluated or
// converted from. Connection, lock, resource and server errors are absent on
// purpose, so they stay fatal.
var tableScopedErrors = map[uint16]bool{
	1142: true, // ER_TABLEACCESS_DENIED_ERROR
	1143: true, // ER_COLUMNACCESS_DENIED_ERROR
	1146: true, // ER_NO_SUCH_TABLE
	1054: true, // ER_BAD_FIELD_ERROR
	1356: true, // ER_VIEW_INVALID
	1242: true, // ER_SUBQUERY_NO_1_ROW, raised by a view's column expression
	1264: true, // ER_WARN_DATA_OUT_OF_RANGE
	1265: true, // WARN_DATA_TRUNCATED
	1292: true, // ER_TRUNCATED_WRONG_VALUE
	1365: true, // ER_DIVISION_BY_ZERO
	1366: true, // ER_TRUNCATED_WRONG_VALUE_FOR_FIELD
	1690: true, // ER_DATA_OUT_OF_RANGE
	3140: true, // ER_INVALID_JSON_TEXT
	3141: true, // ER_INVALID_JSON_TEXT_IN_PARAM
}

// tableScoped reports whether err concerns only the table being read, so the
// rest of the run can go on. An unrecognized error is not table-scoped.
func tableScoped(err error) bool {
	var local *tableError
	if errors.As(err, &local) {
		return true
	}
	var server *mysqldriver.MySQLError
	return errors.As(err, &server) && tableScopedErrors[server.Number]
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

// containJob wraps one table's read job so its table-scoped failure does not
// cancel the other jobs.
func containJob(sink arrowbatch.Inlet, table string, job func(context.Context, querier) error) func(context.Context, querier) error {
	return func(ctx context.Context, q querier) error {
		return contain(ctx, sink, table, job(ctx, q))
	}
}

// planTable plans one table into read jobs whose failures go through contain.
// A planning failure confined to the table is contained too, and the table
// contributes no jobs.
func (s *Source) planTable(ctx context.Context, sink arrowbatch.Inlet, table string, ks *keysetPlan, limit int) ([]func(context.Context, querier) error, error) {
	jobs, err := s.tableJobs(ctx, sink, table, ks, limit)
	if err != nil {
		return nil, contain(ctx, sink, table, err)
	}
	for i, job := range jobs {
		jobs[i] = containJob(sink, table, job)
	}
	return jobs, nil
}
