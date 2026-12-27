package conform

import "github.com/galaxy-io/filament/rowmodel"

// Kind identifies one constraint on a logical type, such as decimal precision.
// Source and sink constraints of the same kind are compared by the same rule.
type Kind string

// Constraint describes a bound on the values of a logical type.
type Constraint interface {
	Kind() Kind
}

// FieldConstraint selects a destination bound based on the field as it
// currently lands and the live column (zero if absent). A nil result skips
// the bound. This lets a connector distinguish native and fallback storage.
type FieldConstraint interface {
	Constraint
	ForField(sourceEngine string, field, live rowmodel.Field) Constraint
}

// ColumnConstraint specializes a type bound for an existing destination column.
type ColumnConstraint interface {
	Constraint
	ForColumn(rowmodel.Field) Constraint
}

// Profile groups constraints by logical type. An omitted type is unbounded:
// a source may emit any value its storage can represent, and a sink imposes
// no additional limits on that type. Treat published profiles as immutable.
type Profile struct {
	Types map[rowmodel.LogicalType][]Constraint
}

// Declared reports whether the connector explicitly describes any types.
// A type with an empty constraint list still counts as declared.
func (p Profile) Declared() bool { return len(p.Types) > 0 }

// Destination describes an existing table. Extra constraints apply to named
// columns in addition to the sink's type bounds. Names match exactly first.
// FoldNames also allows unambiguous case-insensitive matches.
type Destination struct {
	rowmodel.Schema
	Extra     map[string][]Constraint
	FoldNames bool
}

// Add attaches a constraint to a single destination column.
func (d *Destination) Add(name string, c Constraint) {
	if d.Extra == nil {
		d.Extra = make(map[string][]Constraint)
	}
	d.Extra[name] = append(d.Extra[name], c)
}
