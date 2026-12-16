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
	landed := f
	landed.Logical = dst.Logical
	// The native spelling names the type the column no longer is.
	landed.Native = ""
	step := landsAsStep{field: landed, want: arrowbatch.Type(landed)}
	if arrow.TypeEqual(arrowbatch.Type(f), step.want) {
		step.shared = true
		return step, nil
	}
	if !widens(f.Logical, dst.Logical) {
		return nil, fmt.Errorf("%q cannot land as %q without loss", f.Logical, dst.Logical)
	}
	return step, nil
}

// widens reports the storage casts landsAsStep performs.
func widens(from, to rowmodel.LogicalType) bool {
	switch from {
	case rowmodel.LogicalInt16:
		return to == rowmodel.LogicalInt32 || to == rowmodel.LogicalInt64
	case rowmodel.LogicalInt32:
		return to == rowmodel.LogicalInt64
	case rowmodel.LogicalFloat32:
		return to == rowmodel.LogicalFloat64
	case rowmodel.LogicalTime:
		// A time of day as its text, for a destination with no time type.
		return to == rowmodel.LogicalString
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
		unit := c.DataType().(*arrow.Time64Type).Unit.Multiplier()
		var text []byte
		return widen(array.NewStringBuilder(mem), c, n, func(i int) string {
			text = arrowtext.AppendTimeOfDay(text[:0], int64(time.Duration(c.Value(i))*unit/time.Microsecond))
			return string(text)
		}), nil, nil
	}
	return nil, nil, fmt.Errorf("a %q column is stored as %s", s.field.Logical, col.DataType())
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
