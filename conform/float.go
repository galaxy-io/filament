package conform

import (
	"fmt"
	"math"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindFloat bounds the special values of a floating point type.
const KindFloat Kind = "float"

// Rule identities of the float rule.
const (
	RuleFloatNaN      = "float.nan"
	RuleFloatInfinity = "float.infinity"
)

// Float says which IEEE 754 special values a floating point type holds. A
// value it does not hold lands as null.
type Float struct {
	NaN      bool
	Infinity bool
}

// Kind implements Constraint.
func (Float) Kind() Kind { return KindFloat }

type floatRule struct{}

func (floatRule) Kind() Kind { return KindFloat }

func (floatRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if f.Logical != rowmodel.LogicalFloat32 && f.Logical != rowmodel.LogicalFloat64 {
		return nil, fmt.Errorf("a float constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[Float](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[Float](to)
	if err != nil {
		return nil, err
	}
	if src == nil {
		src = &Float{NaN: true, Infinity: true}
	}
	step := floatStep{field: f, nan: src.NaN && !dst.NaN, inf: src.Infinity && !dst.Infinity}
	if !step.nan && !step.inf {
		return nil, nil
	}
	return step, nil
}

// floatStep nulls the special values the destination does not hold.
type floatStep struct {
	field    rowmodel.Field
	nan, inf bool
}

func (s floatStep) Field() rowmodel.Field { return s.field }

func (s floatStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	var nan, inf []int
	visit := func(i int, v float64) {
		switch {
		case math.IsNaN(v):
			if s.nan && col.IsValid(i) {
				nan = append(nan, i)
			}
		case math.IsInf(v, 0):
			if s.inf && col.IsValid(i) {
				inf = append(inf, i)
			}
		}
	}
	switch c := col.(type) {
	case *array.Float32:
		for i, v := range c.Float32Values() {
			visit(i, float64(v))
		}
	case *array.Float64:
		for i, v := range c.Float64Values() {
			visit(i, v)
		}
	default:
		return nil, nil, fmt.Errorf("a float column is stored as %s", col.DataType())
	}
	out := withNulls(mem, col, append(nan, inf...))
	return out, append(nulled(RuleFloatNaN, len(nan)), nulled(RuleFloatInfinity, len(inf))...), nil
}
