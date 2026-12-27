package conform

import (
	"fmt"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/arrowbatch"
	"github.com/galaxy-io/filament/internal/arrowtext"
	"github.com/galaxy-io/filament/rowmodel"
)

// KindLandsAs redirects a logical type the connector does not have.
const KindLandsAs Kind = "lands_as"

// LandsAs says a logical type the connector lacks lands as a wider one that
// holds every value of it, such as int16 as int32. The change is lossless, so
// it is never counted and applies in every mode.
type LandsAs struct {
	Logical rowmodel.LogicalType
}

// Kind implements Constraint.
func (LandsAs) Kind() Kind { return KindLandsAs }

type landsAsRule struct{}

func (landsAsRule) Kind() Kind { return KindLandsAs }

func (landsAsRule) Plan(f rowmodel.Field, _, to Constraint) (Step, error) {
	dst, err := constraintAs[LandsAs](to)
	if err != nil {
		return nil, err
	}
	if dst.Logical == f.Logical {
		return nil, nil
	}
	if !widens(f.Logical, dst.Logical) {
		return nil, fmt.Errorf("%q cannot land as %q without loss", f.Logical, dst.Logical)
	}
	landed := f
	landed.Logical = dst.Logical
	// The native spelling names the type the column no longer is.
	landed.Native = ""
	step := landsAsStep{field: landed, want: arrowbatch.Type(landed)}
	step.shared = arrow.TypeEqual(arrowbatch.Type(f), step.want)
	return step, nil
}

// widens reports the storage casts landsAsStep performs.
func widens(from, to rowmodel.LogicalType) bool {
	switch from {
	case rowmodel.LogicalTime, rowmodel.LogicalUUID, rowmodel.LogicalJSON, rowmodel.LogicalArray, rowmodel.LogicalUnknown:
		return to == rowmodel.LogicalString
	}
	return widensNumber(from, to)
}

func widensNumber(from, to rowmodel.LogicalType) bool {
	switch from {
	case rowmodel.LogicalInt16:
		return to == rowmodel.LogicalInt32 || to == rowmodel.LogicalInt64
	case rowmodel.LogicalInt32:
		return to == rowmodel.LogicalInt64
	case rowmodel.LogicalFloat32:
		return to == rowmodel.LogicalFloat64
	}
	return false
}

// landsAsStep relabels a column, widening its storage when the two logical
// types are stored differently.
type landsAsStep struct {
	field  rowmodel.Field
	want   arrow.DataType
	shared bool
}

func (s landsAsStep) Field() rowmodel.Field { return s.field }

func (s landsAsStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	if s.shared {
		col.Retain()
		return col, nil, nil
	}
	n := col.Len()
	switch c := col.(type) {
	case *array.Int16:
		if s.want.ID() == arrow.INT32 {
			return widen(array.NewInt32Builder(mem), c, n, func(i int) int32 { return int32(c.Value(i)) }), nil, nil
		}
		return widen(array.NewInt64Builder(mem), c, n, func(i int) int64 { return int64(c.Value(i)) }), nil, nil
	case *array.Int32:
		return widen(array.NewInt64Builder(mem), c, n, func(i int) int64 { return int64(c.Value(i)) }), nil, nil
	case *array.Float32:
		return widen(array.NewFloat64Builder(mem), c, n, func(i int) float64 { return float64(c.Value(i)) }), nil, nil
	case *array.Time64:
		return timeAsText(mem, c)
	}
	return nil, nil, fmt.Errorf("a %q column is stored as %s", s.field.Logical, col.DataType())
}

func timeAsText(mem memory.Allocator, c *array.Time64) (arrow.Array, []Alteration, error) {
	unit := c.DataType().(*arrow.Time64Type).Unit.Multiplier()
	if unit != time.Microsecond && unit != time.Nanosecond {
		return nil, nil, fmt.Errorf("unsupported time64 unit %s", unit)
	}
	b := array.NewStringBuilder(mem)
	defer b.Release()
	b.Reserve(c.Len())
	var text []byte
	for i, value := range c.Time64Values() {
		if c.IsNull(i) {
			b.AppendNull()
			continue
		}
		if value < 0 {
			return nil, nil, fmt.Errorf("cannot represent a negative time of day as text")
		}
		text = appendTimeText(text[:0], int64(value), unit)
		b.BinaryBuilder.Append(text)
	}
	return b.NewArray(), nil, nil
}

func appendTimeText(dst []byte, value int64, unit time.Duration) []byte {
	if unit == time.Microsecond {
		return arrowtext.AppendTimeOfDay(dst, value)
	}
	seconds, fraction := value/int64(time.Second), value%int64(time.Second)
	dst = arrowtext.AppendTimeOfDay(dst, seconds*arrowtext.MicrosPerSecond)
	if fraction == 0 {
		return dst
	}
	dst = arrowtext.AppendPadded(append(dst, '.'), fraction, 9)
	for dst[len(dst)-1] == '0' {
		dst = dst[:len(dst)-1]
	}
	return dst
}

// widenBuilder is the part of an Arrow primitive builder widen needs.
type widenBuilder[T any] interface {
	Reserve(int)
	Append(T)
	AppendNull()
	NewArray() arrow.Array
	Release()
}

func widen[T any](b widenBuilder[T], col arrow.Array, n int, value func(int) T) arrow.Array {
	defer b.Release()
	b.Reserve(n)
	for i := range n {
		if col.IsNull(i) {
			b.AppendNull()
			continue
		}
		b.Append(value(i))
	}
	return b.NewArray()
}
