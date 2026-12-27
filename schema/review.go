package schema

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/galaxy-io/filament/rowmodel"
)

// Review is the immutable policy for one named resource in an admitted run.
type Review struct {
	Scope                           string
	Required                        bool
	Approved, Rejected, ColumnTypes map[string]string
	KeepLimits, RetainColumns       []string
}

// Proposal identifies an exact physical change. Its token is a stale-plan
// check, never permission to bypass the connector's policy.
type Proposal struct {
	Column, Kind, Token string
	Allowed             bool
	Decision            string `json:",omitempty"`
}

type (
	reviewKey     struct{}
	reviewContext struct {
		review Review
		record func(Proposal)
	}
)

// WithReview installs a gate inside the connector's protected inspection.
func WithReview(ctx context.Context, review Review, record func(Proposal)) context.Context {
	return context.WithValue(ctx, reviewKey{}, reviewContext{review, record})
}

// ReviewedTarget preserves explicitly retained nullable columns during preview and reconciliation.
func ReviewedTarget(ctx context.Context, actual, desired rowmodel.Schema) rowmodel.Schema {
	gate, ok := ctx.Value(reviewKey{}).(reviewContext)
	if !ok || len(gate.review.RetainColumns) == 0 {
		return desired
	}
	desired = desired.Clone()
	for _, f := range actual.Fields {
		if f.Nullable && !slices.Contains(actual.PrimaryKey, f.Name) && slices.Contains(gate.review.RetainColumns, f.Name) && !slices.ContainsFunc(desired.Fields, func(d rowmodel.Field) bool { return d.Name == f.Name }) {
			desired.Fields = append(desired.Fields, f)
		}
	}
	return desired
}

// PendingError distinguishes a safe change waiting for consent from unsafe drift.
type PendingError struct{ *BlockError }

func (e *PendingError) Unwrap() error { return e.BlockError }

// Pending reports a review gate that can be satisfied by approval.
func Pending(err error) bool {
	var p *PendingError
	return errors.As(err, &p)
}

// RejectedError holds a table without reopening a decision or allowing DDL.
type RejectedError struct{ *BlockError }

func (e *RejectedError) Unwrap() error { return e.BlockError }

// Rejected reports a hold caused only by saved rejections.
func Rejected(err error) bool {
	var r *RejectedError
	return errors.As(err, &r)
}

// Held distinguishes skipped tables from unsafe drift.
func Held(err error) bool { return Pending(err) || Rejected(err) }

// PlanNamed evaluates a protected destination or a read-only inspection identically.
func PlanNamed(ctx context.Context, actual, desired rowmodel.Schema, policy Policy) (rowmodel.Schema, Diff, error) {
	desired = ReviewedTarget(ctx, actual, desired)
	d, err := ResolveNamed(actual, desired, policy)
	reviewErr := reviewChanges(ctx, actual, desired, policy, d)
	if err != nil {
		return desired, d, err
	}
	return desired, d, reviewErr
}

func reviewChanges(ctx context.Context, actual, desired rowmodel.Schema, policy Policy, d Diff) error {
	gate, ok := ctx.Value(reviewKey{}).(reviewContext)
	if !ok || len(d.Changes) == 0 {
		return nil
	}
	var pending, rejected []string
	for _, change := range d.Changes {
		allowed := allowedChange(actual, desired, policy, change)
		raw, err := json.Marshal([]any{gate.review.Scope, desired.Resource, policy, actual.PrimaryKey, desired.PrimaryKey, change})
		if err != nil {
			return err
		}
		token := fmt.Sprintf("%x", sha256.Sum256(raw))
		proposal := Proposal{Column: change.Field, Kind: string(change.Kind), Token: token, Allowed: allowed}
		if gate.review.Required && allowed {
			switch {
			case gate.review.Rejected[change.Field] == token:
				proposal.Decision = "rejected"
				rejected = append(rejected, fmt.Sprintf("change rejected for %q", change.Field))
			case gate.review.Approved[change.Field] == token:
				proposal.Decision = "approved"
			default:
				pending = append(pending, fmt.Sprintf("review required for %q", change.Field))
			}
		}
		if gate.record != nil {
			gate.record(proposal)
		}
	}
	if len(pending) > 0 {
		return &PendingError{&BlockError{Resource: desired.Resource, Reasons: pending}}
	}
	if len(rejected) > 0 {
		return &RejectedError{&BlockError{Resource: desired.Resource, Reasons: rejected}}
	}
	return nil
}
