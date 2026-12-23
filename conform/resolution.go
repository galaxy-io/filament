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

// KindResolution bounds the fractional digits of a time or timestamp.
const KindResolution Kind = "resolution"

// RuleTemporalPrecision counts values that lost fractional digits.
const RuleTemporalPrecision = "temporal.precision"

// Resolution truncates fractional seconds to the destination tick.
type Resolution struct{ Micros int }

// Kind implements Constraint.
func (Resolution) Kind() Kind { return KindResolution }

// ForColumn applies the live destination resolution constraint.
func (r Resolution) ForColumn(f rowmodel.Field) Constraint {
	if r.Micros == 0 {
		return Resolution{Micros: f.Resolution}
	}
	if f.Resolution == 0 {
		return r
	}
	// Both grids must divide a second. Validate before multiplying so
	// malformed catalog metadata cannot overflow the common tick.
	if !validTick(r.Micros) {
		return r
	}
	if !validTick(f.Resolution) {
		return Resolution{Micros: f.Resolution}
	}
	a, b := r.Micros, f.Resolution
	for b != 0 {
		a, b = b, a%b
	}
	return Resolution{Micros: r.Micros / a * f.Resolution}
}

func validTick(micros int) bool { return micros > 0 && 1000000%micros == 0 }

type resolutionRule struct{}

func (resolutionRule) Kind() Kind { return KindResolution }
func (resolutionRule) Plan(f rowmodel.Field, _, to Constraint) (Step, error) {
	dst, err := constraintAs[Resolution](to)
	if err != nil {
		return nil, err
	}
	if dst.Micros == 0 {
		return nil, nil
	}
	if !validTick(dst.Micros) {
		return nil, fmt.Errorf("invalid temporal resolution %d", dst.Micros)
	}
	f.Native = ""
	f.Resolution = dst.Micros
	return resolutionStep{f}, nil
}

type resolutionStep struct{ field rowmodel.Field }

func (s resolutionStep) Field() rowmodel.Field { return s.field }
func (s resolutionStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	dt, ok := col.DataType().(arrow.TemporalWithUnit)
	if !ok || (dt.ID() != arrow.TIMESTAMP && dt.ID() != arrow.TIME64) {
		return nil, nil, fmt.Errorf("unsupported temporal storage %s", col.DataType())
	}
	unit := dt.TimeUnit().Multiplier()
	period := time.Duration(s.field.Resolution) * time.Microsecond
	// Every representable input already lies on the destination grid.
	if unit%period == 0 {
		col.Retain()
		return col, nil, nil
	}
	if period%unit != 0 {
		return nil, nil, fmt.Errorf("resolution %s cannot be represented in %s", period, col.DataType())
	}
	tick := int64(period / unit)
	switch c := col.(type) {
	case *array.Timestamp:
		return truncateFraction(array.NewTimestampBuilder(mem, c.DataType().(*arrow.TimestampType)), c, c.Value, tick)
	case *array.Time64:
		return truncateFraction(array.NewTime64Builder(mem, c.DataType().(*arrow.Time64Type)), c, c.Value, tick)
	}
	return nil, nil, fmt.Errorf("unsupported temporal storage %s", col.DataType())
}

func truncateFraction[T ~int64](b widenBuilder[T], col arrow.Array, value func(int) T, tick int64) (arrow.Array, []Alteration, error) {
	defer b.Release()
	b.Reserve(col.Len())
	var changed, overflow int
	for i := range col.Len() {
		if col.IsNull(i) {
			b.AppendNull()
			continue
		}
		v := int64(value(i))
		if v == math.MinInt64 || v == math.MaxInt64 || v%tick == 0 {
			b.Append(T(v))
			continue
		}
		// Before 1970 dropping fraction digits moves toward the earlier second.
		rem := (v%tick + tick) % tick
		if v <= math.MinInt64+rem {
			overflow++
			b.AppendNull()
			continue
		}
		b.Append(T(v - rem))
		changed++
	}
	counts := nulled(RuleTemporalRange, overflow)
	if changed > 0 {
		counts = append(counts, Alteration{Rule: RuleTemporalPrecision, Action: ActionTruncate, Values: int64(changed)})
	}
	return b.NewArray(), counts, nil
}
