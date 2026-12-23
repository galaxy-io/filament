package conform

import (
	"fmt"
	"math"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindNumber selects the storage width of a numeric column.
const KindNumber Kind = "number"

// Rule identifiers.
const (
	RuleIntegerRange   = "integer.range"
	RuleFloatRange     = "float.range"
	RuleFloatPrecision = "float.precision"
)

// Number fits signed integers and floats to existing columns of the same family.
// Float special values must be handled before a Number constraint.
type Number struct{ Target rowmodel.LogicalType }

// Kind implements Constraint.
func (Number) Kind() Kind { return KindNumber }

// ForColumn applies the live destination number constraint.
func (Number) ForColumn(f rowmodel.Field) Constraint { return Number{Target: f.Logical} }

type numberRule struct{}

func (numberRule) Kind() Kind { return KindNumber }
func (numberRule) Plan(f rowmodel.Field, _, to Constraint) (Step, error) {
	dst, err := constraintAs[Number](to)
	if err != nil {
		return nil, err
	}
	if dst.Target == "" || dst.Target == f.Logical {
		return nil, nil
	}
	if widensNumber(f.Logical, dst.Target) {
		return (landsAsRule{}).Plan(f, nil, LandsAs{Logical: dst.Target})
	}
	if !widensNumber(dst.Target, f.Logical) {
		return nil, fmt.Errorf("cannot safely fit %q into existing %q", f.Logical, dst.Target)
	}
	f.Logical, f.Native = dst.Target, ""
	return numberStep{f}, nil
}

type numberStep struct{ field rowmodel.Field }

func (s numberStep) Field() rowmodel.Field { return s.field }
func (s numberStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	switch c := col.(type) {
	case *array.Int64:
		if s.field.Logical == rowmodel.LogicalInt32 {
			return narrowInteger(array.NewInt32Builder(mem), c, c.Value)
		}
		return narrowInteger(array.NewInt16Builder(mem), c, c.Value)
	case *array.Int32:
		return narrowInteger(array.NewInt16Builder(mem), c, func(i int) int64 { return int64(c.Value(i)) })
	case *array.Float64:
		b := array.NewFloat32Builder(mem)
		defer b.Release()
		b.Reserve(c.Len())
		var overflow, rounded int
		for i, v := range c.Float64Values() {
			if c.IsNull(i) {
				b.AppendNull()
				continue
			}
			value := float32(v)
			if math.IsInf(float64(value), 0) && !math.IsInf(v, 0) {
				overflow++
				b.AppendNull()
				continue
			}
			if !math.IsNaN(v) && float64(value) != v {
				rounded++
			}
			b.Append(value)
		}
		counts := nulled(RuleFloatRange, overflow)
		if rounded > 0 {
			counts = append(counts, Alteration{Rule: RuleFloatPrecision, Action: ActionRound, Values: int64(rounded)})
		}
		return b.NewArray(), counts, nil
	}
	return nil, nil, fmt.Errorf("unsupported number storage %s", col.DataType())
}

func narrowInteger[T int16 | int32](b widenBuilder[T], col arrow.Array, value func(int) int64) (arrow.Array, []Alteration, error) {
	defer b.Release()
	b.Reserve(col.Len())
	var overflow int
	for i := range col.Len() {
		if col.IsNull(i) {
			b.AppendNull()
			continue
		}
		v := value(i)
		n := T(v)
		if int64(n) != v {
			overflow++
			b.AppendNull()
			continue
		}
		b.Append(n)
	}
	return b.NewArray(), nulled(RuleIntegerRange, overflow), nil
}

// IntegerRange restricts the input to inclusive storage limits.
type IntegerRange struct {
	Min, Max int64
	// Unsigned64 selects the full uint64 range instead of Min and Max.
	// Decimal128 carries its upper half without signed overflow.
	Unsigned64 bool
}

// Kind implements Constraint.
func (IntegerRange) Kind() Kind { return "integer_range" }

type integerRangeRule struct{}

func (integerRangeRule) Kind() Kind { return IntegerRange{}.Kind() }
func (integerRangeRule) Plan(f rowmodel.Field, _, to Constraint) (Step, error) {
	r, err := constraintAs[IntegerRange](to)
	if err != nil {
		return nil, err
	}
	switch f.Logical {
	case rowmodel.LogicalDecimal:
		if r.Unsigned64 && f.Scale == 0 && f.Precision == 20 && !f.DecimalAsText {
			return integerRangeStep{f, *r}, nil
		}
	case rowmodel.LogicalInt16, rowmodel.LogicalInt32, rowmodel.LogicalInt64:
		return integerRangeStep{f, *r}, nil
	}
	return nil, fmt.Errorf("cannot check %q against an integer range", f.Logical)
}

type integerRangeStep struct {
	field  rowmodel.Field
	bounds IntegerRange
}

func (s integerRangeStep) Field() rowmodel.Field { return s.field }
func (s integerRangeStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	var rows []int
	for i := range col.Len() {
		if col.IsNull(i) {
			continue
		}
		var v int64
		switch c := col.(type) {
		case *array.Decimal128:
			if c.Value(i).HighBits() != 0 {
				rows = append(rows, i)
			}
			continue
		case *array.Int16:
			v = int64(c.Value(i))
		case *array.Int32:
			v = int64(c.Value(i))
		case *array.Int64:
			v = c.Value(i)
		default:
			return nil, nil, fmt.Errorf("unexpected integer storage %s", col.DataType())
		}
		if !s.bounds.contains(v) {
			rows = append(rows, i)
		}
	}
	return withNulls(mem, col, rows), nulled(RuleIntegerRange, len(rows)), nil
}

func (r IntegerRange) contains(v int64) bool {
	if r.Unsigned64 {
		return v >= 0
	}
	return v >= r.Min && v <= r.Max
}
