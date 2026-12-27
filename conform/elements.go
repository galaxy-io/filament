package conform

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// Elements runs a scalar constraint on the leaves of a serialized array.
// The decoder owns the transport syntax and returns a caller-owned array
// and a function that restores the original dimensions and lower bounds.
type Elements struct {
	Logical rowmodel.LogicalType
	Bound   Constraint
	Decode  func(memory.Allocator, string) (arrow.Array, func(arrow.Array) (string, error), error)
}

// Kind implements Constraint.
func (Elements) Kind() Kind { return "elements" }

type elementsRule struct{ registry *Registry }

func (elementsRule) Kind() Kind { return Elements{}.Kind() }
func (rule elementsRule) Plan(f rowmodel.Field, _, to Constraint) (Step, error) {
	e, err := constraintAs[Elements](to)
	if err != nil {
		return nil, err
	}
	if f.Logical != rowmodel.LogicalArray || e.Decode == nil || e.Bound == nil {
		return nil, fmt.Errorf("expected a serialized array with an element constraint")
	}
	r, err := rule.registry.rule(e.Bound.Kind())
	if err != nil {
		return nil, err
	}
	inner, err := r.Plan(rowmodel.Field{Name: f.Name, Logical: e.Logical, Nullable: true}, nil, e.Bound)
	if err != nil || inner == nil {
		return nil, err
	}
	return elementsStep{f, *e, inner}, nil
}

type elementsStep struct {
	field rowmodel.Field
	codec Elements
	inner Step
}

func (s elementsStep) Field() rowmodel.Field { return s.field }

func (s elementsStep) fit(mem memory.Allocator, v string, budget *batchBudget) (string, []Alteration, error) {
	leaves, encode, err := s.codec.Decode(mem, v)
	if err != nil {
		return "", nil, fmt.Errorf("cannot decode array elements")
	}
	defer leaves.Release()
	out, counts, err := budget.apply(s.inner, mem, leaves)
	if err != nil {
		return "", nil, err
	}
	defer out.Release()
	if out == leaves {
		return v, counts, nil
	}
	result, err := encode(out)
	if err != nil {
		return "", nil, fmt.Errorf("cannot encode fitted array elements")
	}
	return result, counts, nil
}

func (s elementsStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	return s.applyBatch(mem, col, &batchBudget{})
}

func (s elementsStep) applyBatch(mem memory.Allocator, col arrow.Array, budget *batchBudget) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.String)
	if !ok {
		return nil, nil, fmt.Errorf("expected serialized array, got %s", col.DataType())
	}
	b := array.NewStringBuilder(mem)
	defer b.Release()
	b.Reserve(c.Len())
	var totals []Alteration
	for i := range c.Len() {
		if c.IsNull(i) {
			b.AppendNull()
			continue
		}
		v, counts, err := s.fit(mem, c.Value(i), budget)
		if err != nil {
			return nil, nil, err
		}
		b.Append(v)
		// Count one affected outer value per rule, even if several leaves changed.
		attributed := false
		for _, a := range counts {
			if a.Values == 0 {
				continue
			}
			idx := 0
			for idx < len(totals) && (totals[idx].Rule != a.Rule || totals[idx].Action != a.Action) {
				idx++
			}
			if idx == len(totals) {
				totals = append(totals, Alteration{Rule: a.Rule, Action: a.Action})
			}
			totals[idx].Values++
			if attributed {
				totals[idx].Repeated++
			}
			attributed = true
		}
	}
	return b.NewArray(), totals, nil
}
