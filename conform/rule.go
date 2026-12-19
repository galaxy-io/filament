package conform

import (
	"fmt"
	"maps"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/memory"

	"github.com/galaxy-io/filament/rowmodel"
)

// Rule reconciles one kind of constraint. It is stateless and shared by every
// plan compiled from its registry.
type Rule interface {
	// Kind is the constraint kind the rule reconciles.
	Kind() Kind
	// Plan returns the step that fits f into to. from is the source's bound
	// of the same kind, or nil when the source declares none and may emit
	// anything f's storage type carries. A nil Step means f already fits.
	Plan(f rowmodel.Field, from, to Constraint) (Step, error)
}

// Step fits one column. A Step never changes after Rule.Plan returns and may
// be applied from many goroutines at once.
type Step interface {
	// Field is the column as it lands once the step has run.
	Field() rowmodel.Field
	// Apply returns col fitted, for the caller to release, with a count of
	// the values it had to alter. A step that altered nothing may return col
	// itself, retained. A lossless step reports no alterations.
	Apply(mem memory.Allocator, col arrow.Array) (arrow.Array, []Alteration, error)
}

// Registry holds the rule for each constraint kind.
type Registry struct {
	rules map[Kind]Rule
}

// Rules returns a registry of the built-in rules. A connector with a
// constraint kind of its own registers its rule on the result.
func Rules() *Registry {
	r := &Registry{rules: make(map[Kind]Rule)}
	for _, rule := range []Rule{
		landsAsRule{},
		numberRule{},
		integerRangeRule{},
		resolutionRule{},
		decimalRule{},
		floatRule{},
		temporalRule{},
		timeRule{},
		textRule{},
		jsonRule{},
		uuidRule{},
		binaryRule{},
		enumRule{},
		elementsRule{registry: r},
		unsupportedRule{},
	} {
		r.rules[rule.Kind()] = rule
	}
	return r
}

// Register adds a rule, replacing any rule of the same kind.
func (r *Registry) Register(rule Rule) {
	if r.rules == nil {
		r.rules = make(map[Kind]Rule)
	}
	r.rules[rule.Kind()] = rule
}

// Clone returns an independent copy of the registry.
func (r *Registry) Clone() *Registry {
	clone := &Registry{rules: maps.Clone(r.rules)}
	if _, ok := clone.rules[Elements{}.Kind()].(elementsRule); ok {
		clone.Register(elementsRule{registry: clone})
	}
	return clone
}

func (r *Registry) rule(k Kind) (Rule, error) {
	rule, ok := r.rules[k]
	if !ok {
		return nil, fmt.Errorf("no rule is registered for constraint kind %q", k)
	}
	return rule, nil
}

// constraintAs narrows a constraint to the rule's own type. A nil constraint
// narrows to nil.
func constraintAs[C Constraint](c Constraint) (*C, error) {
	if c == nil {
		return nil, nil
	}
	typed, ok := c.(C)
	if !ok {
		var want C
		return nil, fmt.Errorf("constraint kind %q is declared as %T, not %T", c.Kind(), c, want)
	}
	return &typed, nil
}
