package schema

import (
	"errors"
	"testing"

	"github.com/galaxy-io/filament/rowmodel"
)

func TestReviewGate(t *testing.T) {
	actual := rowmodel.Schema{Resource: "orders", Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt32}}}
	target := &testTarget{model: actual}
	desired := actual.Clone()
	desired.Fields = append(desired.Fields, rowmodel.Field{Name: "region", Nullable: true, Logical: rowmodel.LogicalString}, rowmodel.Field{Name: "extra", Nullable: true, Logical: rowmodel.LogicalBool})
	review := Review{Required: true, Approved: map[string]string{}}
	var proposals []Proposal
	ctx := WithReview(t.Context(), review, func(p Proposal) { proposals = append(proposals, p) })
	blocked := func(model rowmodel.Schema, policy Policy) {
		t.Helper()
		if err := Reconcile(ctx, target, model, policy); !errors.Is(err, ErrBlocked) || len(target.added) != 0 {
			t.Fatalf("unexpected migration %v %v", target.added, err)
		}
	}
	blocked(desired, SafeWiden)
	if len(proposals) != 2 || !proposals[0].Allowed || !proposals[1].Allowed {
		t.Fatal(proposals)
	}
	review.Rejected = map[string]string{proposals[1].Column: proposals[1].Token}
	ctx = WithReview(t.Context(), review, nil)
	if err := Reconcile(ctx, target, desired, SafeWiden); !Pending(err) {
		t.Fatalf("missing second decision: %v", err)
	}
	review.Approved[proposals[0].Column] = proposals[0].Token
	if err := Reconcile(ctx, target, desired, SafeWiden); !Rejected(err) || Pending(err) || len(target.added) > 0 {
		t.Fatalf("rejected change was not held: %v", err)
	}
	delete(review.Rejected, proposals[1].Column)
	blocked(desired, SafeWiden)
	review.Approved[proposals[1].Column] = proposals[1].Token
	stale := desired.Clone()
	stale.Fields[1].Logical = rowmodel.LogicalInt64
	blocked(stale, SafeWiden)
	blocked(desired, Strict)
	if err := Reconcile(ctx, target, desired, SafeWiden); err != nil || len(target.added) != 1 {
		t.Fatalf("approved changes %v: %v", target.added, err)
	}
}

func TestReviewRetain(t *testing.T) {
	target := &testTarget{model: rowmodel.Schema{Resource: "t", Fields: []rowmodel.Field{{Name: "id", Logical: rowmodel.LogicalInt64}, {Name: "legacy", Logical: rowmodel.LogicalString, Nullable: true}}}}
	desired := target.model.Clone()
	desired.Fields = desired.Fields[:1]
	ctx := WithReview(t.Context(), Review{RetainColumns: []string{"legacy"}}, nil)
	if err := ReconcileModel(ctx, target, &desired, Strict); err != nil || !desired.Equal(target.model) {
		t.Fatalf("retention failed %v: %v", desired, err)
	}
	desired.Fields = desired.Fields[:1]
	target.model.Fields[1].Nullable = false
	if err := ReconcileModel(ctx, target, &desired, SafeWiden); !errors.Is(err, ErrBlocked) {
		t.Fatalf("unsafe retention %v", err)
	}
}
