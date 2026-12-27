package bigquery

import (
	"context"
	"errors"
	"fmt"

	"google.golang.org/api/googleapi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// errResourceAborted blocks a table discarded by AbortResource.
var errResourceAborted = errors.New("bigquery sink: resource aborted")

// IsolatesResources reports whether this session contains a failed table.
// Every table uploads into its own stage and pending stream and is published
// by its own query job at Commit, so nothing is shared that one table's
// failure could leave half written for another.
func (s *Sink) IsolatesResources() bool { return s.isolate }

// AbortResource discards a table before Commit: it stops the table's upload
// worker, releases its queued payloads, and excludes it from publication. The
// pending stream is never committed, so its rows never reach the destination.
// The stage table is deleted with the rest at Commit or Abort and otherwise
// expires. It fails when the worker does not stop in time or publication has
// already started, because then the outcome is not known.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	if !s.isolate || s.client == nil || s.lifecycle == nil || s.committing.Load() {
		return sinkstate.ErrState
	}
	state, ok := s.tables[resource]
	if !ok {
		_ = s.lifecycle.FailResource(resource, errResourceAborted)
		return nil
	}
	state.mu.Lock()
	if state.publishing || state.published {
		state.mu.Unlock()
		return fmt.Errorf("bigquery sink: abort %s: publication already started", resource)
	}
	state.aborted = true
	_ = s.lifecycle.FailResource(resource, errResourceAborted)
	queue, cancel, done := state.queue, state.cancel, state.done
	state.mu.Unlock()
	if queue == nil {
		return nil // nothing was queued, so no stream or stage exists
	}
	cancel()
	queue.close()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("bigquery sink: abort %s: upload worker still running: %w", resource, ctx.Err())
	}
}

// publishable returns the tables Commit publishes, in name order. A table that
// failed on its own but was not aborted means the engine still counts it as
// healthy; publishing the rest would report it complete, so Commit fails.
func (s *Sink) publishable() ([]*tableState, error) {
	all := s.orderedTables()
	out := make([]*tableState, 0, len(all))
	for _, state := range all {
		if state.aborted {
			continue
		}
		if err := s.lifecycle.ResourceFailure(state.definition.name); err != nil {
			return nil, fmt.Errorf("bigquery sink: %s failed and was not aborted: %w", state.definition.name, err)
		}
		out = append(out, state)
	}
	return out, nil
}

// failResource blocks one table and stops its upload worker. The caller holds
// state.mu or is that table's worker.
func (s *Sink) failResource(state *tableState, err error) error {
	scoped := s.lifecycle.FailResource(state.definition.name, err)
	if state.cancel != nil {
		state.cancel()
	}
	return scoped
}

// settleApply records a failed Apply that may have queued part of its batch.
// Under isolation a failure confined to the table, or one caused by the
// table's own earlier failure, blocks that table only. Everything else, and
// every failure without isolation, poisons the session as before.
func (s *Sink) settleApply(ctx context.Context, state *tableState, err error) error {
	if s.isolate && s.ctx.Err() == nil && ctx.Err() == nil {
		name := state.definition.name
		if cause := s.lifecycle.ResourceFailure(name); cause != nil && state.ctx != nil && state.ctx.Err() != nil {
			return s.failResource(state, cause)
		}
		if tableScoped(err) {
			return s.failResource(state, err)
		}
	}
	s.fail(err)
	return err
}

// failTable records an upload worker failure. Under isolation, a failure
// confined to the table, or the cancellation of a table already failed or
// aborted while the session is healthy, stays with that table.
func (s *Sink) failTable(state *tableState, err error) {
	if s.isolate && s.ctx.Err() == nil && (tableScoped(err) || state.ctx.Err() != nil) {
		_ = s.failResource(state, err)
		return
	}
	s.fail(err)
}

// tableFault marks a failure that concerns one destination table only: its
// rows, its destination schema, or rows the service rejected for it.
type tableFault struct{ err error }

func (f tableFault) Error() string { return f.err.Error() }
func (f tableFault) Unwrap() error { return f.err }

// tableScoped classifies conservatively. Only failures that name one table's
// object or data are confined: rows or schemas rejected for it, and API
// errors whose every reason is invalid, notFound or accessDenied (or, without
// reasons, HTTP 400 or 404). Quota, rate limit, backend, auth, transport,
// cancellation, offset and protocol failures end the session.
func tableScoped(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var fault tableFault
	if errors.As(err, &fault) {
		return true
	}
	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		if len(apiErr.Errors) == 0 {
			return apiErr.Code == 400 || apiErr.Code == 404
		}
		for _, item := range apiErr.Errors {
			switch item.Reason {
			case "invalid", "notFound", "accessDenied":
			default:
				return false
			}
		}
		return true
	}
	if st, ok := status.FromError(err); ok {
		switch st.Code() {
		case codes.InvalidArgument, codes.NotFound:
			return true
		}
	}
	return false
}

// DrainResourceWrites closes upload queues but leaves every stage unpublished
// and available for resource cleanup until Commit.
func (s *Sink) DrainResourceWrites(ctx context.Context) (map[string]error, error) {
	stop := context.AfterFunc(ctx, s.cancel)
	defer stop()
	s.seal()
	s.workers.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.lifecycle.ResourceFailures(), s.failure()
}
