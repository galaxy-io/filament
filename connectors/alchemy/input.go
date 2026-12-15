package alchemy

import (
	"fmt"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// scalarInputs rejects a function whose input holds a list or struct, which parameters cannot fill.
func scalarInputs(schema *arrow.Schema) error {
	for _, f := range schema.Fields() {
		if arrow.IsNested(f.Type.ID()) {
			return fmt.Errorf("alchemy: function input %q is %s; a source function takes only scalar inputs", f.Name, f.Type)
		}
	}
	return nil
}

// inputBatch builds the one-row batch a function takes from params, one value per input field.
func inputBatch(schema *arrow.Schema, params map[string]any) (arrow.RecordBatch, error) {
	if err := scalarInputs(schema); err != nil {
		return nil, err
	}
	for name := range params {
		if len(schema.FieldIndices(name)) == 0 {
			return nil, fmt.Errorf("alchemy: parameter %q is not an input of the function", name)
		}
	}
	b := array.NewRecordBuilder(memory.DefaultAllocator, schema)
	defer b.Release()
	for i, f := range schema.Fields() {
		v, ok := params[f.Name]
		if (!ok || v == nil) && !f.Nullable && f.Type.ID() == arrow.BOOL {
			// A form shows an unset checkbox as unchecked without storing it.
			v, ok = false, true
		}
		if !ok || v == nil {
			if !f.Nullable {
				return nil, fmt.Errorf("alchemy: parameter %q is required", f.Name)
			}
			b.Field(i).AppendNull()
			continue
		}
		text, err := parameterText(v)
		if err != nil {
			return nil, fmt.Errorf("alchemy: parameter %q: %w", f.Name, err)
		}
		if text == "" && f.Nullable && !arrow.IsBaseBinary(f.Type.ID()) {
			// A cleared text input stores an empty string, which only a string or binary column can hold.
			b.Field(i).AppendNull()
			continue
		}
		if err := b.Field(i).AppendValueFromString(text); err != nil {
			return nil, fmt.Errorf("alchemy: parameter %q is not a %s: %w", f.Name, f.Type, err)
		}
	}
	return b.NewRecordBatch(), nil
}

// parameterText renders a config value the way Arrow parses a scalar from text.
func parameterText(v any) (string, error) {
	switch v := v.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	}
	return "", fmt.Errorf("%v is not a scalar", v)
}
