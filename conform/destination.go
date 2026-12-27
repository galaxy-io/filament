package conform

import (
	"fmt"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// WithColumns supplies the table, including connector-specific constraints.
func WithColumns(d Destination) Option { return func(c *compiler) { c.destination = d } }

// Enum requires an exact member of the destination set.
type Enum struct{ Labels []string }

// Kind implements Constraint.
func (Enum) Kind() Kind { return "enum" }

// RuleEnumInvalid counts values outside the allowed set.
const RuleEnumInvalid = "enum.invalid"

type enumRule struct{}

func (enumRule) Kind() Kind { return Enum{}.Kind() }
func (enumRule) Plan(f rowmodel.Field, _, to Constraint) (Step, error) {
	e, err := constraintAs[Enum](to)
	if err != nil {
		return nil, err
	}
	if f.Logical != rowmodel.LogicalString {
		return nil, fmt.Errorf("cannot map %q to an enum", f.Logical)
	}
	labels := make(map[string]bool, len(e.Labels))
	for _, s := range e.Labels {
		labels[s] = true
	}
	return enumStep{f, labels}, nil
}

type enumStep struct {
	field  rowmodel.Field
	labels map[string]bool
}

func (s enumStep) Field() rowmodel.Field { return s.field }
func (s enumStep) Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error) {
	c, ok := col.(*array.String)
	if !ok {
		return nil, nil, fmt.Errorf("expected enum labels, got %s", col.DataType())
	}
	var rows []int
	for i := range c.Len() {
		if c.IsValid(i) && !s.labels[c.Value(i)] {
			rows = append(rows, i)
		}
	}
	return withNulls(mem, col, rows), nulled(RuleEnumInvalid, len(rows)), nil
}

// Unsupported blocks a mapped destination column before any data is written.
// Unmapped columns do not prevent using the rest of the table.
type Unsupported struct{ Reason string }

// Kind implements Constraint.
func (Unsupported) Kind() Kind { return "unsupported" }

type unsupportedRule struct{}

func (unsupportedRule) Kind() Kind { return Unsupported{}.Kind() }
func (unsupportedRule) Plan(_ rowmodel.Field, _, to Constraint) (Step, error) {
	u, err := constraintAs[Unsupported](to)
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("unsupported destination column: %s", u.Reason)
}
