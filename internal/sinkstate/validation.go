package sinkstate

import (
	"fmt"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/arrowbatch"
)

// ValidateBatch scopes rejected rows to their resource before a sink performs
// any writes. Session setup and policy negotiation errors stay with the caller.
func ValidateBatch(name string, policy filament.WritePolicy, batch *arrowbatch.Batch, isolate bool) error {
	if policy.Capability.Mode == filament.WriteReplace {
		policy.Capability.AcceptsOps = []filament.Operation{filament.OpInsert}
	}
	if err := policy.ValidateBatch(batch.Resource, batch); err != nil {
		cause := fmt.Errorf("%s sink: %w", name, err)
		if isolate {
			return &filament.ResourceError{Resource: batch.Resource, Err: cause}
		}
		return cause
	}
	return nil
}
