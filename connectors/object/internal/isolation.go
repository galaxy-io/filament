package object

import (
	"context"
	"errors"
	"sync"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/internal/sinkstate"
)

// ErrResourceAborted rejects work for a resource whose uploads were discarded.
var ErrResourceAborted = errors.New("object sink: resource was aborted")

// resourceScopedError marks a failure confined to one resource's object:
// its schema, its encoded bytes, its key, or a store error naming only that
// object. The message is the wrapped error's.
type resourceScopedError struct{ err error }

func (e resourceScopedError) Error() string { return e.err.Error() }
func (e resourceScopedError) Unwrap() error { return e.err }

// ResourceScoped marks err as confined to the resource being written.
func ResourceScoped(err error) error {
	if err == nil {
		return nil
	}
	return resourceScopedError{err: err}
}

// IsResourceScoped reports whether err was marked by ResourceScoped.
func IsResourceScoped(err error) bool {
	var scoped resourceScopedError
	return errors.As(err, &scoped)
}

// Isolation tracks resource failures for one object-sink session. Every
// resource streams to its own object, and nothing is visible until Commit, so
// a session can drop one resource and publish the rest. Strict sessions use
// it only to admit Apply, and their failures pass through untouched.
type Isolation struct {
	enabled   bool
	lifecycle sinkstate.Lifecycle
	mu        sync.Mutex
	aborted   map[string]struct{}
}

// NewIsolation starts tracking for a freshly opened session.
func NewIsolation(enabled bool) *Isolation {
	i := &Isolation{enabled: enabled, aborted: map[string]struct{}{}}
	i.lifecycle.Open()
	_ = i.lifecycle.MarkBegun()
	return i
}

// Enabled reports whether the session isolates resource failures.
func (i *Isolation) Enabled() bool { return i != nil && i.enabled }

// CheckApply admits an Apply for resource. It rejects a resource that failed
// or was aborted, and every resource once the session itself failed.
func (i *Isolation) CheckApply(resource string) error {
	if i.Aborted(resource) {
		return &filament.ResourceError{Resource: resource, Err: errors.Join(sinkstate.ErrState, ErrResourceAborted)}
	}
	return i.lifecycle.CheckApplyResource(resource)
}

// Settle records a failed Apply. Under isolation a failure that scoped
// accepts blocks that resource only and returns a *filament.ResourceError.
// Cancellation and every other failure poison the session. Strict sessions
// return err unchanged, exactly as before isolation existed.
func (i *Isolation) Settle(resource string, err error, scoped func(error) bool) error {
	if err == nil || !i.Enabled() {
		return err
	}
	if errors.Is(err, ErrResourceAborted) {
		return &filament.ResourceError{Resource: resource, Err: errors.Join(sinkstate.ErrState, err)}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		i.lifecycle.Fail(err)
		return err
	}
	var resourceErr *filament.ResourceError
	if (errors.As(err, &resourceErr) && resourceErr.Resource == resource) || scoped(err) {
		return i.lifecycle.FailResource(resource, err)
	}
	i.lifecycle.Fail(err)
	return err
}

// Failure returns the failure that poisoned the session, if any.
func (i *Isolation) Failure() error {
	if i == nil {
		return nil
	}
	return i.lifecycle.Failure()
}

// MarkAborted excludes resource from every later Apply and from Commit.
func (i *Isolation) MarkAborted(resource string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.aborted[resource] = struct{}{}
}

// Aborted reports whether resource was aborted in this session.
func (i *Isolation) Aborted(resource string) bool {
	if i == nil {
		return false
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	_, ok := i.aborted[resource]
	return ok
}

// ResourceFailures returns the current resource-local write errors.
func (i *Isolation) ResourceFailures() map[string]error { return i.lifecycle.ResourceFailures() }
