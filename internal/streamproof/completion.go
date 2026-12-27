// Package streamproof carries process-local pipeline completion evidence. Only
// trusted Filament internals can construct it; it is not a serialized credential.
package streamproof

import (
	"maps"
	"slices"

	"github.com/galaxy-io/filament/rowmodel"
	"github.com/galaxy-io/filament/schema"
)

// ResourceTotals records completed Apply totals for one destination resource.
type ResourceTotals struct{ Rows, Bytes int64 }

// Completion binds accepted native boundaries and applied totals to one epoch.
// Its zero value is invalid; exported accessors return independently owned data.
type Completion struct {
	conformed      map[string][]rowmodel.ConformedValues
	messageSchemas map[string]schema.MessageLayout
	binding        string
	positions      rowmodel.DomainPositions
	rows, bytes    int64
	resources      map[string]ResourceTotals
}

// New is called by the pipeline only after all covered Apply calls complete.
func New(binding string, positions rowmodel.DomainPositions, rows, nbytes int64, resources map[string]ResourceTotals) Completion {
	return Completion{binding: binding, positions: positions.Clone(), rows: rows, bytes: nbytes, resources: maps.Clone(resources)}
}

// NewWithMessageSchemas binds decoder layouts to the same sealed completion.
func NewWithMessageSchemas(binding string, positions rowmodel.DomainPositions, rows, nbytes int64, resources map[string]ResourceTotals, layouts map[string]schema.MessageLayout) Completion {
	c := New(binding, positions, rows, nbytes, resources)
	c.messageSchemas = schema.CloneMessageLayouts(layouts)
	return c
}

// MessageSchemas returns independent copies of the accepted decoder layouts.
func (c Completion) MessageSchemas() map[string]schema.MessageLayout {
	return schema.CloneMessageLayouts(c.messageSchemas)
}

// Binding returns the immutable epoch identity.
func (c Completion) Binding() string { return c.binding }

// Positions returns the accepted source boundary positions, independently owned.
func (c Completion) Positions() rowmodel.DomainPositions { return c.positions.Clone() }

// Totals returns completed Apply record and byte totals.
func (c Completion) Totals() (int64, int64) { return c.rows, c.bytes }

// Resources returns independently owned per-resource Apply totals.
func (c Completion) Resources() map[string]ResourceTotals { return maps.Clone(c.resources) }

// WithConformance binds aggregate alterations to a sealed epoch.
func WithConformance(c Completion, counts map[string][]rowmodel.ConformedValues) Completion {
	c.conformed = cloneCounts(counts)
	return c
}

// Conformed returns a copy of the epoch's changes by resource.
func (c Completion) Conformed() map[string][]rowmodel.ConformedValues {
	return cloneCounts(c.conformed)
}

func cloneCounts(counts map[string][]rowmodel.ConformedValues) map[string][]rowmodel.ConformedValues {
	out := maps.Clone(counts)
	for name, values := range counts {
		out[name] = slices.Clone(values)
	}
	return out
}
