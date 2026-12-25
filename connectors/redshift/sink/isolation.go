package redshift

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// errResourceAborted blocks further writes to a resource after AbortResource.
var errResourceAborted = errors.New("resource aborted")

// IsolatesResources reports whether this session contains a failed resource.
// Each Apply stages its own S3 objects under a table- and run-scoped key,
// loads them into its own temporary tables, and commits one transaction for
// one destination, so one table's failure touches no other table.
func (s *Sink) IsolatesResources() bool { return s.isolate && s.pool != nil }

// AbortResource discards what a failed resource can still lose. Append and
// keyed writes, and their ledger entries, are durable on Apply and are kept.
// It deletes any staged S3 object whose post-Apply cleanup failed and, for a
// full replacement, drops the run-scoped replacement table and its ledger
// entries so Commit never promotes it. Any cleanup failure is returned.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	if !s.isolate || s.pool == nil {
		return sinkstate.ErrState
	}
	if err := s.lifecycle.CheckAbort(); err != nil {
		return err
	}
	_ = s.lifecycle.FailResource(resource, errResourceAborted)

	s.mu.Lock()
	if s.aborted == nil {
		s.aborted = map[string]bool{}
	}
	s.aborted[resource] = true
	leftover := s.leftover[resource]
	delete(s.leftover, resource)
	s.mu.Unlock()

	var errs []error
	if err := s.retryStaged(ctx, resource, leftover); err != nil {
		errs = append(errs, err)
	}
	if table, ok := s.tables[resource]; ok {
		if err := s.discardReplacement(ctx, table); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Sink) isAborted(resource string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.aborted[resource]
}

// retryStaged attempts every retained key and keeps only failed deletions
// for a later resource or session abort.
func (s *Sink) retryStaged(ctx context.Context, resource string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	failed, first := s.staging.remove(ctx, keys)
	if first == nil {
		return nil
	}
	s.keepLeftover(resource, failed)
	return fmt.Errorf("redshift sink: delete %d staged objects for %q: %w", len(failed), resource, first)
}

// discardStaged deletes a batch's staged objects after Apply and remembers
// the ones it could not delete for resource or session abort.
func (s *Sink) discardStaged(ctx context.Context, resource string, staged stagedBatch) {
	if failed, _ := s.staging.remove(ctx, staged.keys()); s.isolate && len(failed) > 0 {
		s.keepLeftover(resource, failed)
	}
}

func (s *Sink) keepLeftover(resource string, keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.leftover == nil {
		s.leftover = map[string][]string{}
	}
	s.leftover[resource] = append(s.leftover[resource], keys...)
}

// destinationError marks a failure of a statement that touches only one
// destination table. Only these are candidates for resource scope. dataOnly
// marks a load into a transaction-local table, where only a rejected value is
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

// tableScopedWrite reports whether a failed write concerns only its table: a
// missing privilege, table or column (SQLSTATE class 42) on a statement
// against the destination, or a rejected value or constraint (classes 22 and
// 23). S3 staging, the shared replay ledger, temporary-table creation,
// connection, cluster, internal (XX000) and unrecognized failures end the
// session.
func tableScopedWrite(err error) bool {
	var dest *destinationError
	if !errors.As(err, &dest) {
		return false
	}
	var pgErr *pgconn.PgError
	if !errors.As(dest.err, &pgErr) || len(pgErr.Code) < 2 {
		return false
	}
	switch pgErr.Code[:2] {
	case "22", "23":
		return true
	case "42":
		return !dest.dataOnly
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
