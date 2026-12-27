package iceberg

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

var _ filament.ResourceIsolatingSink = (*Sink)(nil)

// errResourceAborted blocks a resource discarded by AbortResource.
var errResourceAborted = errors.New("iceberg sink: resource aborted")

// IsolatesResources reports whether this session contains a failed table.
// Streamed files remain unpublished until each table's catalog commit.
func (s *Sink) IsolatesResources() bool { return s.isolate }

// AbortResource discards a table before Commit. It releases the table's
// buffer, spill file and uncommitted data files. It fails when the session
// is closed or failed, or the table was already committed.
func (s *Sink) AbortResource(ctx context.Context, resource string) error {
	if !s.isolate || s.active == nil {
		return sinkstate.ErrState
	}
	if failure := s.lifecycle.Failure(); failure != nil {
		return errors.Join(sinkstate.ErrState, failure)
	}
	st := s.active
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.committed[resource] {
		return fmt.Errorf("iceberg sink: abort %s: already committed to the catalog", resource)
	}
	_ = s.lifecycle.FailResource(resource, errResourceAborted)
	if rb := st.buf[resource]; rb != nil {
		if err := rb.close(ctx); err != nil {
			return err
		}
		delete(st.buf, resource)
	}
	st.aborted[resource] = true
	return nil
}

// publishable returns the stage's resources to commit, without aborted ones.
// A resource that failed but was not aborted is still counted healthy by the
// engine; committing the rest would report it complete, so Commit fails
// before touching the catalog. The caller holds st.mu.
func (s *Sink) publishable(st *stage) ([]string, error) {
	for resource, err := range s.lifecycle.ResourceFailures() {
		if !st.aborted[resource] {
			return nil, fmt.Errorf("iceberg sink: %s failed and was not aborted: %w", resource, err)
		}
	}
	all := s.stageResources(st)
	sort.Strings(all)
	out := make([]string, 0, len(all))
	for _, resource := range all {
		if st.aborted[resource] {
			continue
		}
		out = append(out, resource)
	}
	return out, nil
}

// tableFault marks a failure that concerns one table's rows only: a batch its
// write policy rejects, or a batch whose schema differs from the table's
// earlier batches.
type tableFault struct{ err error }

func (f tableFault) Error() string { return f.err.Error() }
func (f tableFault) Unwrap() error { return f.err }

// tableScoped classifies conservatively. Only the marked per-table data
// failures are confined. Missing schemas or keys, mixed policies, spill I/O
// and cancellation end the session. Catalog, storage and auth failures happen
// only at Commit, which always fails the run.
func tableScoped(err error) bool {
	var fault tableFault
	return errors.As(err, &fault)
}
