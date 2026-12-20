package deltalog

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Schema is a table schema as metaData.schemaString holds it.
type Schema struct {
	Type   string        `json:"type"`
	Fields []SchemaField `json:"fields"`
}

// SchemaField is one column. Type is a primitive name such as "long", or an
// object for a struct, array, or map.
type SchemaField struct {
	Name     string          `json:"name"`
	Type     json.RawMessage `json:"type"`
	Nullable bool            `json:"nullable"`
	Metadata map[string]any  `json:"metadata"`
}

// NewSchema is a schema of fields.
func NewSchema(fields ...SchemaField) Schema {
	return Schema{Type: "struct", Fields: fields}
}

// Column is a nullable column of a primitive type.
func Column(name, typ string) SchemaField {
	raw, _ := json.Marshal(typ) // a string always marshals
	return SchemaField{Name: name, Type: raw, Nullable: true, Metadata: map[string]any{}}
}

// Primitive returns the field's type name, or false for a nested type.
func (f SchemaField) Primitive() (string, bool) {
	var name string
	if err := json.Unmarshal(f.Type, &name); err != nil {
		return "", false
	}
	return name, true
}

// ParseSchema reads a schemaString.
func ParseSchema(s string) (Schema, error) {
	var schema Schema
	if err := json.Unmarshal([]byte(s), &schema); err != nil {
		return Schema{}, fmt.Errorf("parse table schema: %w", err)
	}
	if schema.Type != "struct" {
		return Schema{}, fmt.Errorf("parse table schema: type %q is not struct", schema.Type)
	}
	return schema, nil
}

// String renders the schema as a schemaString.
func (s Schema) String() string {
	for i := range s.Fields {
		if s.Fields[i].Metadata == nil {
			s.Fields[i].Metadata = map[string]any{}
		}
	}
	out, _ := json.Marshal(s) // raw types came from JSON, so they marshal
	return string(out)
}

// Field finds a column by name. Delta resolves column names without regard
// to case.
func (s Schema) Field(name string) (SchemaField, bool) {
	for _, f := range s.Fields {
		if strings.EqualFold(f.Name, name) {
			return f, true
		}
	}
	return SchemaField{}, false
}

// invariantsKey is the column metadata a writer of version 2 must enforce.
const invariantsKey = "delta.invariants"

// hasInvariants reports whether any column, nested ones included, carries an
// invariant expression.
func (s Schema) hasInvariants() bool {
	for _, f := range s.Fields {
		if fieldHasInvariants(f) {
			return true
		}
	}
	return false
}

func fieldHasInvariants(f SchemaField) bool {
	if _, ok := f.Metadata[invariantsKey]; ok {
		return true
	}
	return typeHasInvariants(f.Type)
}

// typeHasInvariants looks inside a nested type for columns with invariants.
func typeHasInvariants(raw json.RawMessage) bool {
	var nested struct {
		Type        string          `json:"type"`
		Fields      []SchemaField   `json:"fields"`
		ElementType json.RawMessage `json:"elementType"`
		KeyType     json.RawMessage `json:"keyType"`
		ValueType   json.RawMessage `json:"valueType"`
	}
	if err := json.Unmarshal(raw, &nested); err != nil {
		return false // a primitive type name
	}
	for _, f := range nested.Fields {
		if fieldHasInvariants(f) {
			return true
		}
	}
	for _, t := range []json.RawMessage{nested.ElementType, nested.KeyType, nested.ValueType} {
		if len(t) > 0 && typeHasInvariants(t) {
			return true
		}
	}
	return false
}

// invalidNameChars are the characters a column name may not hold unless the
// table maps column names, which needs a newer protocol.
const invalidNameChars = " ,;{}()\n\t="

// CheckColumnName rejects a name that a table without column mapping cannot
// hold.
func CheckColumnName(name string) error {
	if name == "" {
		return fmt.Errorf("column name is empty")
	}
	if i := strings.IndexAny(name, invalidNameChars); i >= 0 {
		return fmt.Errorf("column %q has %q, and Delta tables without column mapping do not allow spaces, tabs, newlines, or any of ,;{}()= in column names", name, name[i:i+1])
	}
	return nil
}
