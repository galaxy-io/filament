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

// UUID says the type parses what it stores, so text that is not a UUID lands
// as null. A source declares it to say every value it emits is one.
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
	var rows []int
	for i := range c.Len() {
		if c.IsValid(i) && uuid.Validate(c.Value(i)) != nil {
			rows = append(rows, i)
		}
	}
	return withNulls(mem, col, rows), nulled(RuleUUIDInvalid, len(rows)), nil
}
