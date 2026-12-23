package conform

import (
	"fmt"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindTime bounds the range of a time of day type.
const KindTime Kind = "time"

// RuleTimeRange is the rule identity of a time outside the range.
const RuleTimeRange = "time.range"

// Time is the inclusive range a time type holds, counted from midnight. A
// value outside it lands as null.
type Time struct {
	Min, Max time.Duration
}

// The ranges most time types have.
var (
	// Day runs from midnight to the last microsecond before the next.
	Day = Time{Max: 24*time.Hour - time.Microsecond}
	// DayThroughMidnight also holds 24:00:00, the end of the day.
	DayThroughMidnight = Time{Max: 24 * time.Hour}
)

// Kind implements Constraint.
func (Time) Kind() Kind { return KindTime }

type timeRule struct{}

func (timeRule) Kind() Kind { return KindTime }

func (timeRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if f.Logical != rowmodel.LogicalTime {
		return nil, fmt.Errorf("a time constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[Time](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[Time](to)
	if err != nil {
		return nil, err
	}
	if src != nil && src.Min >= dst.Min && src.Max <= dst.Max {
		return nil, nil
	}
	return timeStep{field: f, min: dst.Min, max: dst.Max}, nil
}

// timeStep nulls the values outside the destination's range.
type timeStep struct {
	field    rowmodel.Field
	min, max time.Duration
}

func (s timeStep) Field() rowmodel.Field { return s.field }

func (s timeStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.Time64)
	if !ok {
		return nil, nil, fmt.Errorf("a time column is stored as %s", col.DataType())
	}
	unit := c.DataType().(*arrow.Time64Type).Unit.Multiplier()
	lo, hi := arrow.Time64(s.min/unit), arrow.Time64(s.max/unit)
	if s.min%unit > 0 {
		lo++
	}
	if s.max%unit < 0 {
		hi--
	}
	var rows []int
	for i, v := range c.Time64Values() {
		if (v < lo || v > hi) && c.IsValid(i) {
			rows = append(rows, i)
		}
	}
	return withNulls(mem, col, rows), nulled(RuleTimeRange, len(rows)), nil
}
