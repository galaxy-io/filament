package conform

import (
	"fmt"
	"math"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindTemporal bounds the calendar range of a date or timestamp type.
const KindTemporal Kind = "temporal"

// RuleTemporalZero identifies a source date without a calendar month or day.
const RuleTemporalZero = "temporal.zero"

// RuleTemporalRange is the rule identity of a value outside the range.
const RuleTemporalRange = "temporal.range"

// Temporal is the inclusive calendar range a date or timestamp type holds. A
// nil bound is open on that side. A value outside the range lands as null.
type Temporal struct {
	Min *time.Time
	Max *time.Time
	// Infinity reports that the type holds the infinity sentinels, which
	// travel as the least and greatest values of the storage type. They are
	// then exempt from the range. A type that does not hold them takes them
	// as null, whatever its range.
	Infinity bool
}

// Kind implements Constraint.
func (Temporal) Kind() Kind { return KindTemporal }

type temporalRule struct{}

func (temporalRule) Kind() Kind { return KindTemporal }

func (temporalRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	switch f.Logical {
	case rowmodel.LogicalDate, rowmodel.LogicalTimestamp, rowmodel.LogicalTimestampTZ:
	default:
		return nil, fmt.Errorf("a temporal constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[Temporal](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[Temporal](to)
	if err != nil {
		return nil, err
	}
	step := temporalStep{field: f, infinity: dst.Infinity}
	// Snapshot just the bounds the source does not already guarantee.
	if dst.Min != nil && (src == nil || src.Min == nil || src.Min.Before(*dst.Min)) {
		step.min = new(*dst.Min)
	}
	if dst.Max != nil && (src == nil || src.Max == nil || src.Max.After(*dst.Max)) {
		step.max = new(*dst.Max)
	}
	step.sentinels = !dst.Infinity && (src == nil || src.Infinity)
	if step.min == nil && step.max == nil && !step.sentinels {
		return nil, nil
	}
	return step, nil
}

// temporalStep nulls the values outside the destination's calendar range.
type temporalStep struct {
	field    rowmodel.Field
	min, max *time.Time
	// infinity keeps the storage extremes and sentinels nulls them. Neither
	// leaves them to the range alone.
	infinity, sentinels bool
}

func (s temporalStep) Field() rowmodel.Field { return s.field }

func (s temporalStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	var rows []int
	switch c := col.(type) {
	case *array.Date32:
		lo, hi := s.bounds(24 * time.Hour)
		for i, v := range c.Date32Values() {
			if s.infinity && (v == math.MinInt32 || v == math.MaxInt32) {
				continue
			}
			sentinel := s.sentinels && (v == math.MinInt32 || v == math.MaxInt32)
			if (sentinel || int64(v) < lo || int64(v) > hi) && c.IsValid(i) {
				rows = append(rows, i)
			}
		}
	case *array.Timestamp:
		lo, hi := s.bounds(c.DataType().(*arrow.TimestampType).Unit.Multiplier())
		for i, v := range c.TimestampValues() {
			if s.infinity && (v == math.MinInt64 || v == math.MaxInt64) {
				continue
			}
			sentinel := s.sentinels && (v == math.MinInt64 || v == math.MaxInt64)
			if (sentinel || int64(v) < lo || int64(v) > hi) && c.IsValid(i) {
				rows = append(rows, i)
			}
		}
	default:
		return nil, nil, fmt.Errorf("a temporal column is stored as %s", col.DataType())
	}
	return withNulls(mem, col, rows), nulled(RuleTemporalRange, len(rows)), nil
}

// bounds returns an inverted interval when no finite stored value can fit.
func (s temporalStep) bounds(unit time.Duration) (lo, hi int64) {
	lo, hi = math.MinInt64, math.MaxInt64
	if s.min != nil {
		if v, ok := sinceEpoch(*s.min, unit, true); ok {
			lo = v
		} else if s.min.Unix() >= 0 {
			return 1, 0
		}
	}
	if s.max != nil {
		if v, ok := sinceEpoch(*s.max, unit, false); ok {
			hi = v
		} else if s.max.Unix() < 0 {
			return 1, 0
		}
	}
	return lo, hi
}

// sinceEpoch counts whole units from the Unix epoch to t, rounding toward
// the inside of the range t bounds: up for a minimum and down for a maximum.
func sinceEpoch(t time.Time, unit time.Duration, isMin bool) (int64, bool) {
	perSecond := int64(time.Second / unit)
	sec, nsec := t.Unix(), int64(t.Nanosecond())
	if perSecond == 0 { // a unit longer than a second: days
		secPerUnit := int64(unit / time.Second)
		v := floorDiv(sec, secPerUnit)
		if isMin && (sec%secPerUnit != 0 || nsec != 0) {
			v++
		}
		return v, true
	}
	sub := nsec / int64(unit)
	if isMin && nsec%int64(unit) != 0 {
		sub++
	}
	// Keep the partial seconds at both ends of the int64 range. The
	// fractional part can bring an otherwise overflowing second into range.
	if sec < 0 {
		sec++
		sub -= perSecond
		if sec < math.MinInt64/perSecond || sec*perSecond < math.MinInt64-sub {
			return 0, false
		}
	} else if sec > math.MaxInt64/perSecond || sec*perSecond > math.MaxInt64-sub {
		return 0, false
	}
	return sec*perSecond + sub, true
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
