package schema

import (
	"context"
	"slices"
	"strings"

	"github.com/galaxy-io/filament/rowmodel"
)

// Target is an existing, protected destination table. The connector owns table
// creation, type normalization, locks and transaction lifetime. AddNullable must
// restore protection before returning if DDL releases the destination's locks.
type Target interface {
	Inspect(context.Context) (rowmodel.Schema, error)
	AddNullable(context.Context, []rowmodel.Field) error
}

// CompareNamed compares tables addressed by column name, ignoring physical order.
// Both models must already use the connector's canonical physical types.
func CompareNamed(actual, desired rowmodel.Schema) (Diff, error) {
	actual, desired = actual.Clone(), desired.Clone()
	less := func(a, b rowmodel.Field) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(actual.Fields, less)
	slices.SortFunc(desired.Fields, less)
	return Compare(actual, desired)
}

// Reconcile validates the entire diff before invoking DDL, then verifies it.
// Additions are passed together so connectors can use one ALTER statement.
// It never creates, truncates or commits. On error, committed DDL may remain on
// nontransactional destinations. A retry always inspects the actual table.
func Reconcile(ctx context.Context, target Target, desired rowmodel.Schema, policy Policy) error {
	return ReconcileModel(ctx, target, &desired, policy)
}

// ReconcileModel also returns the complete model for write-time revalidation.
// Retained columns are checked but never added to the writer's input.
func ReconcileModel(ctx context.Context, target Target, model *rowmodel.Schema, policy Policy) error {
	desired := *model
	if err := policy.Validate(); err != nil {
		return err
	}
	actual, err := target.Inspect(ctx)
	if err != nil {
		return err
	}
	desired, diff, err := PlanNamed(ctx, actual, desired, policy)
	*model = desired
	Observe(ctx, "sink", desired.Resource, policy, diff)
	if err != nil {
		return err
	}
	if len(diff.Changes) == 0 {
		return nil
	}
	if err := applyChanges(ctx, target, desired.Resource, diff.Changes); err != nil {
		return err
	}
	actual, err = target.Inspect(ctx)
	if err != nil {
		return err
	}
	_, err = ResolveNamed(actual, desired, Strict)
	return err
}

type replacementKey struct{}

// WithDeferredReplacements collects destructive resets during bounded preparation.
// The runner releases them only after all review gates have been resolved.
func WithDeferredReplacements(ctx context.Context, enqueue func(func() error)) context.Context {
	return context.WithValue(ctx, replacementKey{}, enqueue)
}

// DeferReplacement reports whether the runner took ownership of the reset.
func DeferReplacement(ctx context.Context, reset func() error) bool {
	enqueue, ok := ctx.Value(replacementKey{}).(func(func() error))
	if ok {
		enqueue(reset)
	}
	return ok
}

func applyChanges(ctx context.Context, target Target, resource string, changes []Change) error {
	fields := make([]rowmodel.Field, 0, len(changes))
	for _, change := range changes {
		if change.Kind == ChangeType {
			w, ok := target.(WideningTarget)
			if !ok {
				return &BlockError{Resource: resource, Reasons: []string{"destination cannot widen columns"}}
			}
			return w.ApplyChanges(ctx, changes)
		}
		fields = append(fields, *change.After)
	}
	return target.AddNullable(ctx, fields)
}
