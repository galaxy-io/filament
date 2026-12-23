// Package conform fits a resource's values to what its destination can store.
//
// A connector declares a Profile: the bounds of its type system, as data. The
// source's profile says what it may emit and the sink's what it accepts.
// Compile turns the two and a schema into a Plan, which rewrites the schema a
// sink materializes and the batches it receives. A column gets a step only
// where the source's domain reaches outside the sink's, so a compatible pair
// costs nothing.
//
// Every alteration a plan makes is lossy and is counted by column and rule.
// Lossless changes, such as widening an integer, are never counted and apply
// in every mode.
package conform

import (
	"github.com/galaxy-io/filament/rowmodel"
)

// constraint returns the profile's bound of one kind on a logical type.
func (p Profile) constraint(t rowmodel.LogicalType, k Kind) Constraint {
	for _, c := range p.Types[t] {
		if c.Kind() == k {
			return c
		}
	}
	return nil
}

// Mode decides what a plan does with a value the destination cannot store.
type Mode uint8

// The conformance modes.
const (
	// Conform alters the value to its best fit and counts the alteration.
	Conform Mode = iota
	// Enforce fails on the first value that would have to be altered.
	Enforce
)

// Action is what a rule did to a value.
type Action string

// The alterations a rule can make.
const (
	ActionNull  Action = "null"
	ActionRound Action = "round"
	// ActionTruncate cut a value to the longest prefix that fits.
	ActionTruncate Action = "truncate"
	// ActionStrip removed characters the destination does not hold.
	ActionStrip Action = "strip"
	// ActionReplace swapped bytes the destination does not hold for a
	// placeholder.
	ActionReplace Action = "replace"
)

// Alteration counts the values one rule altered in one column of a batch.
type Alteration struct {
	// Rule is the stable identity of what was altered and why, such as
	// "decimal.nan". It is safe to persist and to use as a metric attribute.
	Rule   string
	Action Action
	Values int64
	// Sum Values - Repeated across a column's alterations to count distinct
	// changed cells. Overlap has no ordering guarantee. When rounding causes
	// overflow, both rules count the value and decimal.scale carries the overlap.
	Repeated int64
}

// ColumnAlteration is an Alteration with the column it happened in.
type ColumnAlteration struct {
	Column string
	Alteration
}
