package hubspot

import (
	"context"
	"errors"
	"net/http"

	"github.com/galaxy-io/filament"
)

var _ filament.ResourceIsolatingSource = (*Source)(nil)

// IsolatesResourceFailures reports that a quarantined object stops alone: its
// reader returns quietly on filament.ErrResourceQuarantined and the other
// objects keep reading.
func (*Source) IsolatesResourceFailures() bool { return true }

// resourceFault marks a failure confined to one object type: a response or
// record that does not have the shape the source reads, or a property the
// object does not expose. It never wraps a sink or transport error.
type resourceFault struct{ err error }

func (e *resourceFault) Error() string { return e.err.Error() }
func (e *resourceFault) Unwrap() error { return e.err }

func resourceScoped(err error) error {
	if err == nil {
		return nil
	}
	return &resourceFault{err: err}
}

// scopedStatus lists HubSpot responses that refuse one object type while the
// token and the account stay usable for the others. The common case is 403
// MISSING_SCOPES on an object whose scope the private app was not granted.
// 401 (the token itself), 429 (the account's budget, already retried) and
// 5xx (already retried, indistinguishable from an outage) stay fatal.
var scopedStatus = map[int]bool{
	http.StatusBadRequest:          true,
	http.StatusForbidden:           true,
	http.StatusNotFound:            true,
	http.StatusMethodNotAllowed:    true,
	http.StatusConflict:            true,
	http.StatusGone:                true,
	http.StatusUnprocessableEntity: true,
}

// isResourceScoped reports whether err leaves every other object readable.
// An unrecognized error is fatal.
func isResourceScoped(err error) bool {
	var fault *resourceFault
	if errors.As(err, &fault) {
		return true
	}
	var api *apiError
	return errors.As(err, &api) && scopedStatus[api.Status]
}

// contain decides what one object's failure does. Without a reporter (strict
// mode) the error is returned unchanged. Under isolation an object the engine
// already quarantined stops quietly, a resource-scoped failure is reported and
// the caller moves on, and anything else is returned and fails the run.
// stopped reports that the object was not read.
func contain(ctx context.Context, failures filament.ResourceFailureReporter, resource string, err error) (stopped bool, fatal error) {
	if err == nil {
		return false, nil
	}
	if failures == nil || ctx.Err() != nil {
		return false, err
	}
	if errors.Is(err, filament.ErrResourceQuarantined) {
		return true, nil
	}
	if !isResourceScoped(err) {
		return false, err
	}
	failures.FailResource(resource, err)
	return true, nil
}
