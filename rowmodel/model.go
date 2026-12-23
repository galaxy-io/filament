// Package rowmodel defines the connector-neutral row schema and per-row metadata.
// It deliberately has no dependency on Arrow or the root filament package.
package rowmodel

import "slices"

// LogicalType is a portable, engine-independent column type.
type LogicalType string

// Portable column types.
const (
	LogicalUnknown     LogicalType = ""
	LogicalBool        LogicalType = "bool"
	LogicalInt16       LogicalType = "int16"
	LogicalInt32       LogicalType = "int32"
	LogicalInt64       LogicalType = "int64"
	LogicalFloat32     LogicalType = "float32"
	LogicalFloat64     LogicalType = "float64"
	LogicalDecimal     LogicalType = "decimal"
	LogicalString      LogicalType = "string"
	LogicalBytes       LogicalType = "bytes"
	LogicalDate        LogicalType = "date"
	LogicalTime        LogicalType = "time"
	LogicalTimestamp   LogicalType = "timestamp"
	LogicalTimestampTZ LogicalType = "timestamptz"
	LogicalJSON        LogicalType = "json"
	LogicalUUID        LogicalType = "uuid"
	LogicalArray       LogicalType = "array"
)

// LogicalTypes lists every known logical type; LogicalUnknown is not one.
var LogicalTypes = []LogicalType{
	LogicalBool, LogicalInt16, LogicalInt32, LogicalInt64, LogicalFloat32, LogicalFloat64, LogicalDecimal,
	LogicalString, LogicalBytes, LogicalDate, LogicalTime, LogicalTimestamp, LogicalTimestampTZ,
	LogicalJSON, LogicalUUID, LogicalArray,
}

// Known reports whether t is one of LogicalTypes.
func (t LogicalType) Known() bool { return slices.Contains(LogicalTypes, t) }

// Operation is the change kind carried by a row.
type Operation uint8

// Row operations.
const (
	OpInsert Operation = iota
	OpUpdate
	OpDelete
)

// Schema is one resource's column layout.
type Schema struct {
	envelope          bool
	projectedEnvelope bool
	Resource          string
	// DestinationResource names the output object without changing source identity.
	// Empty preserves the source resource name.
	DestinationResource string
	Fields              []Field
	PrimaryKey          []string
	Engine              string
}

// Equal reports whether two supplied schemas describe the same resource model.
func (s Schema) Equal(other Schema) bool {
	return s.envelope == other.envelope && s.projectedEnvelope == other.projectedEnvelope && s.Resource == other.Resource && s.DestinationResource == other.DestinationResource && s.Engine == other.Engine &&
		slices.Equal(s.PrimaryKey, other.PrimaryKey) && slices.Equal(s.Fields, other.Fields)
}

// Clone returns an independently owned schema. Connectors commonly reuse and
// mutate discovery buffers, so registries must not retain their backing slices.
func (s Schema) Clone() Schema {
	s.Fields = slices.Clone(s.Fields)
	s.PrimaryKey = slices.Clone(s.PrimaryKey)
	return s
}

// Field describes one portable column and its source-native spelling.
type Field struct {
	Name      string
	Nullable  bool
	Logical   LogicalType
	Native    string
	Precision int
	Scale     int
	// DecimalAsText keeps the declared precision and scale while using UTF-8
	// storage, even when the precision fits decimal128.
	DecimalAsText bool `json:",omitempty"`
	// Resolution is microseconds per time or timestamp tick. Zero is unspecified.
	Resolution int `json:",omitempty"`
	// Length limits a string in characters or binary data in bytes. Zero is unbounded.
	Length int `json:",omitempty"`
}

// MutationPosition orders whole transactions within one table baseline.
// All batches of a transaction carry the same position. A zero value means
// the source makes no replay guarantee.
type MutationPosition struct {
	Baseline string
	Commit   uint64
}

// Meta accompanies a row without becoming an Arrow column.
type Meta struct {
	// Unchanged lists zero-based fields inherited from the previous row on
	// update. Supply a null placeholder for each. EndRow borrows the slice.
	Unchanged []int
	Position  MutationPosition
	Op        Operation
	Key       []string
	Coarse    bool
	LSN       string
	Seq       uint64
	Stream    *StreamMeta
}
