package conform

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindBinary bounds the length of a bytes type.
const KindBinary Kind = "binary"

// RuleBinaryLength is the rule identity of a value with more bytes than the
// destination holds. A prefix of it would be a different value, so it lands
// as null.
const RuleBinaryLength = "binary.length"

// Binary bounds a bytes type.
type Binary struct {
	Fixed bool // A shorter value would be padded with zero bytes.
	// MaxBytes is the longest value the type holds. Zero is no limit.
	MaxBytes     int
	DefaultBytes int // Limit when no column width was specified.
}

// Kind implements Constraint.
func (Binary) Kind() Kind { return KindBinary }

// ForColumn intersects the binary type and column limits.
func (b Binary) ForColumn(f rowmodel.Field) Constraint {
	if f.Logical == rowmodel.LogicalBytes && f.Length > 0 && (b.MaxBytes == 0 || f.Length < b.MaxBytes) {
		b.MaxBytes = f.Length
	}
	return b
}

type binaryRule struct{}

func (binaryRule) Kind() Kind { return KindBinary }

func (binaryRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if f.Logical != rowmodel.LogicalBytes {
		return nil, fmt.Errorf("a binary constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[Binary](from)
	if err != nil {
		return nil, err
	}
	dst, err := constraintAs[Binary](to)
	if err != nil {
		return nil, err
	}
	if dst.MaxBytes == 0 {
		dst.MaxBytes = dst.DefaultBytes
	}
	if dst.MaxBytes == 0 || (!dst.Fixed && src != nil && src.MaxBytes > 0 && src.MaxBytes <= dst.MaxBytes) {
		return nil, nil
	}
	return binaryStep{field: f, max: dst.MaxBytes, fixed: dst.Fixed}, nil
}

// binaryStep nulls the values longer than the destination holds.
type binaryStep struct {
	field rowmodel.Field
	max   int
	fixed bool
}

func (s binaryStep) Field() rowmodel.Field { return s.field }

func (s binaryStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.Binary)
	if !ok {
		return nil, nil, fmt.Errorf("a bytes column is stored as %s", col.DataType())
	}
	if s.fixed {
		return s.pad(mem, c)
	}
	var rows []int
	for i := range c.Len() {
		if c.IsValid(i) && c.ValueLen(i) > s.max {
			rows = append(rows, i)
		}
	}
	return withNulls(mem, col, rows), nulled(RuleBinaryLength, len(rows)), nil
}

// RuleBinaryPadding counts the fixed-width values extended with zero bytes.
const RuleBinaryPadding = "binary.padding"

func (s binaryStep) pad(mem memory.Allocator, c *array.Binary) (arrow.Array, []Alteration, error) {
	b := array.NewBinaryBuilder(mem, arrow.BinaryTypes.Binary)
	defer b.Release()
	var overflow, padded int
	buf := make([]byte, s.max)
	for i := range c.Len() {
		switch {
		case c.IsNull(i):
			b.AppendNull()
		case c.ValueLen(i) > s.max:
			overflow++
			b.AppendNull()
		case c.ValueLen(i) == s.max:
			b.Append(c.Value(i))
		default:
			padded++
			n := copy(buf, c.Value(i))
			clear(buf[n:])
			b.Append(buf)
		}
	}
	counts := nulled(RuleBinaryLength, overflow)
	if padded > 0 {
		counts = append(counts, Alteration{Rule: RuleBinaryPadding, Action: ActionReplace, Values: int64(padded)})
	}
	return b.NewArray(), counts, nil
}
