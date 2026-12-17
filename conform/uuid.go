package conform

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/google/uuid"

	"github.com/galaxy-io/filament/rowmodel"
)

// KindUUID requires a UUID type to hold a value its destination can parse.
const KindUUID Kind = "uuid"

// RuleUUIDInvalid is the rule identity of text that is not a UUID.
const RuleUUIDInvalid = "uuid.invalid"

// UUID requires the standard 36-character spelling. A source declares it
// when it emits that spelling. Other valid spellings convert losslessly.
type UUID struct{}

// Kind implements Constraint.
func (UUID) Kind() Kind { return KindUUID }

type uuidRule struct{}

func (uuidRule) Kind() Kind { return KindUUID }

func (uuidRule) Plan(f rowmodel.Field, from, to Constraint) (Step, error) {
	if f.Logical != rowmodel.LogicalUUID {
		return nil, fmt.Errorf("a UUID constraint cannot bound %q", f.Logical)
	}
	src, err := constraintAs[UUID](from)
	if err != nil {
		return nil, err
	}
	if _, err := constraintAs[UUID](to); err != nil {
		return nil, err
	}
	if src != nil {
		return nil, nil
	}
	return uuidStep{field: f}, nil
}

// uuidStep nulls the values that are not UUIDs.
type uuidStep struct {
	field rowmodel.Field
}

func (s uuidStep) Field() rowmodel.Field { return s.field }

func (s uuidStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.String)
	if !ok {
		return nil, nil, fmt.Errorf("a UUID column is stored as %s", col.DataType())
	}
	var invalid []int
	normalize := false
	for i := range c.Len() {
		if c.IsNull(i) {
			continue
		}
		v := c.Value(i)
		if uuid.Validate(v) != nil {
			invalid = append(invalid, i)
		} else if len(v) != 36 {
			normalize = true
		}
	}
	counts := nulled(RuleUUIDInvalid, len(invalid))
	if !normalize {
		return withNulls(mem, col, invalid), counts, nil
	}

	b := array.NewStringBuilder(mem)
	defer b.Release()
	b.Reserve(c.Len())
	for i := range c.Len() {
		if len(invalid) > 0 && i == invalid[0] {
			invalid = invalid[1:]
			b.AppendNull()
			continue
		}
		if c.IsNull(i) {
			b.AppendNull()
			continue
		}
		v := c.Value(i)
		if len(v) != 36 {
			id, err := uuid.Parse(v)
			if err != nil {
				return nil, nil, fmt.Errorf("cannot normalize validated UUID")
			}
			v = id.String()
		}
		b.Append(v)
	}
	return b.NewArray(), counts, nil
}
