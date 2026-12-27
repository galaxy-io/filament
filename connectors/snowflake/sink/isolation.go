package snowflake

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gosnowflake "github.com/snowflakedb/gosnowflake/v2"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// errResourceAborted blocks further writes to a resource after AbortResource.
var errResourceAborted = errors.New("resource aborted")

// IsolatesResources reports whether this session contains a failed resource.
// Each Apply stages its own file under a table- and run-scoped stage path and
// loads it with its own COPY or MERGE transaction, so one table's failure
// leaves every other table's writes and the session intact.
func (s *Sink) IsolatesResources() bool { return s.isolate && s.db != nil }

// AbortResource discards what a failed resource can still lose. Appends and
// keyed merges are durable on Apply and are kept. It removes any staged file
// the resource left behind in its run-scoped stage directory and, for a full
// replacement, truncates the partially loaded table exactly as a whole-run
// Abort would. Any cleanup failure is returned.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	if !s.isolate || s.db == nil {
		return sinkstate.ErrState
	}
	if err := s.lifecycle.CheckAbort(); err != nil {
		return err
	}
	_ = s.lifecycle.FailResource(resource, errResourceAborted)
	table, ok := s.tables[resource]
	if !ok {
		return nil
	}
	var errs []error
	directory := stageDirectory(table, s.run)
	//nolint:gosec // directory is the user stage plus generated path components.
	if _, err := s.db.ExecContext(ctx, "REMOVE "+directory); err != nil {
		errs = append(errs, fmt.Errorf("snowflake sink: remove staged files for %q: %w", resource, err))
	}
	if table.replace {
		if _, err := s.db.ExecContext(ctx, "TRUNCATE TABLE "+table.qualified); err != nil { //nolint:gosec // identifier is quoted
			errs = append(errs, fmt.Errorf("snowflake sink: truncate replacement %s: %w", table.qualified, err))
		}
	}
	return errors.Join(errs...)
}

// destinationError marks a failure of a statement that touches only one
// destination table. Only these are candidates for resource scope. dataOnly
// marks a load into a session-local table, where only a rejected value is
// confined to the resource.
type destinationError struct {
	err      error
	dataOnly bool
}

func (e *destinationError) Error() string { return e.err.Error() }
func (e *destinationError) Unwrap() error { return e.err }

func onDestination(err error) error {
	if err == nil {
		return nil
	}
	return &destinationError{err: err}
}

func onLoad(err error) error {
	if err == nil {
		return nil
	}
	return &destinationError{err: err, dataOnly: true}
}

// Snowflake error numbers that concern one object.
const (
	sfInvalidIdentifier      = 904  // 000904 (42000) invalid identifier
	sfObjectMissing          = 2003 // 002003 (42S02/02000) object does not exist or not authorized
	sfObjectMissingOrDenied  = 2043 // 002043 (02000) object does not exist, or operation cannot be performed
	sfInsufficientPrivileges = 3001 // 003001 (42501) insufficient privileges
)

// tableScopedWrite reports whether a failed write concerns only its table: a
// missing or unauthorized table or column on a statement against that table,
// or a value the table rejects (a 100xxx data error with SQLSTATE class 22 or
// 23). Stage uploads, connection, authentication, warehouse, quota, and
// unrecognized failures end the session.
func tableScopedWrite(err error) bool {
	var dest *destinationError
	if !errors.As(err, &dest) {
		return false
	}
	var sf *gosnowflake.SnowflakeError
	if !errors.As(dest.err, &sf) {
		return false
	}
	if sf.Number >= 100000 && sf.Number < 101000 &&
		(strings.HasPrefix(sf.SQLState, "22") || strings.HasPrefix(sf.SQLState, "23")) {
		return true
	}
	if dest.dataOnly {
		return false
	}
	switch sf.Number {
	case sfInvalidIdentifier, sfObjectMissing, sfObjectMissingOrDenied, sfInsufficientPrivileges:
		return true
	default:
		return false
	}
}

// settleApply records a failed Apply. Strict sessions return the error
// unchanged. Under isolation a table-scoped failure blocks that resource only
// and is returned as a *filament.ResourceError; every other failure poisons
// the session.
func (s *Sink) settleApply(resource string, err error) error {
	if err == nil || !s.isolate {
		return err
	}
	var scoped *filament.ResourceError
	if errors.As(err, &scoped) || tableScopedWrite(err) {
		return s.lifecycle.FailResource(resource, err)
	}
	s.lifecycle.Fail(err)
	return err
}
