package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/galaxy-io/filament/connectors/http/template"

	"github.com/galaxy-io/filament/connectors/http/errs"
	"github.com/galaxy-io/filament/connectors/http/internal/paths"
	"github.com/galaxy-io/filament/connectors/http/internal/scalar"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/rowmodel"
)

func schemaFields(res manifest.Resource) []rowmodel.Field {
	if len(res.Fields) == 0 {
		fields := make([]rowmodel.Field, 0, len(res.PrimaryKey)+1)
		for _, key := range res.PrimaryKey {
			fields = append(fields, rowmodel.Field{
				Name:     key,
				Nullable: false,
				Logical:  rowmodel.LogicalString,
				Native:   "string",
			})
		}
		fields = append(fields, rowmodel.Field{
			Name:     "data",
			Nullable: false,
			Logical:  rowmodel.LogicalJSON,
			Native:   "json",
		})
		return fields
	}
	fields := make([]rowmodel.Field, 0, len(res.Fields))
	for _, f := range res.Fields {
		fields = append(fields, rowmodel.Field{
			Name:      f.Name,
			Nullable:  f.Nullable,
			Logical:   logicalType(f.Type),
			Native:    f.Type,
			Precision: f.Precision, Scale: f.Scale,
		})
	}
	return fields
}

func projectRecord(res manifest.Resource, record map[string]any, parent Capture, configs ...map[string]string) (map[string]any, bool, error) {
	if len(res.Fields) == 0 {
		return record, false, nil
	}
	var config map[string]string
	if len(configs) > 0 {
		config = configs[0]
	}
	out := make(map[string]any, len(res.Fields))
	var remainder map[string]any
	for _, field := range res.Fields {
		if field.Value != nil {
			value, err := template.Render(*field.Value, template.Scope{Config: config, Parent: parent})
			if err != nil {
				return nil, false, fmt.Errorf("project %s: %w", field.Name, err)
			}
			out[field.Name], err = coerceValue(field.Type, value)
			if err != nil {
				return nil, false, err
			}
			continue
		}
		if len(field.Tuple) > 0 {
			value, err := projectTuple(field, res, record, parent, config)
			if err != nil {
				return nil, false, err
			}
			out[field.Name] = value
			continue
		}
		if field.Mode == "remainder" {
			if remainder == nil {
				remainder = recordRemainder(record, res.Fields, parent)
			}
			out[field.Name] = remainder
			continue
		}
		if field.MaxString != "" {
			value, err := projectedPathValue(field.Path, record, parent)
			if err != nil && !errors.Is(err, errs.ErrPathMissing) && !errors.Is(err, errs.ErrPathNull) {
				return nil, false, err
			}
			var maximum string
			if items, ok := value.([]any); ok {
				for _, item := range items {
					if obj, ok := item.(map[string]any); ok {
						v, _ := obj[field.MaxString].(string)
						if v > maximum {
							maximum = v
						}
					}
				}
			} else if value != nil {
				return nil, false, fmt.Errorf("project field %q: max_string requires an array", field.Name)
			}
			if maximum == "" {
				out[field.Name] = nil
			} else {
				out[field.Name] = maximum
			}
			continue
		}
		if len(field.Shape) > 0 {
			value, ok, err := shapedValue(field, record, parent)
			if err != nil {
				return nil, false, fmt.Errorf("project field %q: %w", field.Name, err)
			}
			if !ok && field.Nullable {
				out[field.Name] = nil
			} else {
				out[field.Name] = value
			}
			continue
		}
		value, err := projectedValue(field, record, parent)
		if err != nil {
			if field.Nullable && (errors.Is(err, errs.ErrPathMissing) || errors.Is(err, errs.ErrPathNull)) {
				out[field.Name] = nil
				continue
			}
			return nil, false, fmt.Errorf("project field %q: %w", field.Name, err)
		}
		out[field.Name] = value
	}
	return out, true, nil
}

func projectTuple(field manifest.FieldSpec, res manifest.Resource, record map[string]any, parent Capture, config map[string]string) (string, error) {
	values := make([]string, len(field.Tuple))
	for i, path := range field.Tuple {
		if strings.HasPrefix(path, "literal:") {
			values[i] = strings.TrimPrefix(path, "literal:")
			continue
		}
		if strings.HasPrefix(path, "query:") {
			q := url.Values{}
			for _, key := range strings.Split(strings.TrimPrefix(path, "query:"), ",") {
				value, err := template.Render(res.Query[key], template.Scope{Config: config, Parent: parent})
				if err != nil {
					return "", err
				}
				if value != "" {
					q.Set(key, value)
				}
			}
			values[i] = q.Encode()
			continue
		}
		value, err := projectedPathValue(path, record, parent)
		if err != nil {
			if errors.Is(err, errs.ErrPathMissing) || errors.Is(err, errs.ErrPathNull) {
				continue
			}
			return "", err
		}
		values[i], err = scalarString(value)
		if err != nil {
			return "", err
		}
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func recordRemainder(record map[string]any, fields manifest.FieldList, captured Capture) map[string]any {
	out := deepCopyMap(record)
	for _, field := range fields {
		if field.Value != nil || len(field.Tuple) > 0 || field.MaxString != "" || field.Mode == "remainder" {
			continue
		}
		if len(field.Shape) > 0 {
			for _, path := range field.Shape {
				deleteProjectedPath(out, path, captured)
			}
		} else {
			deleteProjectedPath(out, field.Path, captured)
		}
	}
	return out
}

func deleteProjectedPath(out map[string]any, path string, captured Capture) {
	if path == "" || path == "$" {
		return
	}
	if _, ok := capturedKey(path, captured); ok {
		return
	}
	deletePath(out, paths.Split(path))
}

// capturedKey returns the capture key a path reads, when it reads a captured
// value rather than the record: a parent capture (parent.<key>) or, for a
// webhook resource, delivery metadata (delivery.<name>). Only a delivery
// carries delivery keys, so an API record's own delivery object is still read
// from the record.
func capturedKey(path string, captured Capture) (string, bool) {
	if key, ok := strings.CutPrefix(path, "parent."); ok {
		return key, true
	}
	if strings.HasPrefix(path, manifest.DeliveryPathPrefix) {
		if _, ok := captured[path]; ok {
			return path, true
		}
	}
	return "", false
}

// capturedValue returns the captured value a path names. A missing or empty
// capture is a missing path, as it is for a parent that captured nothing.
func capturedValue(path, key string, captured Capture) (string, error) {
	value, ok := captured[key]
	if !ok || value == "" {
		return "", fmt.Errorf("%w: %s", errs.ErrPathMissing, path)
	}
	return value, nil
}

func deepCopyMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return deepCopyMap(x)
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = deepCopyValue(item)
		}
		return out
	default:
		return v
	}
}

func deletePath(node map[string]any, segs []string) {
	if len(segs) == 0 {
		return
	}
	if len(segs) == 1 {
		delete(node, segs[0])
		return
	}
	next, ok := node[segs[0]].(map[string]any)
	if !ok {
		return
	}
	deletePath(next, segs[1:])
	if len(next) == 0 {
		delete(node, segs[0])
	}
}

func projectedValue(field manifest.FieldSpec, record map[string]any, parent Capture) (any, error) {
	if key, ok := capturedKey(field.Path, parent); ok {
		value, err := capturedValue(field.Path, key, parent)
		if err != nil {
			return nil, err
		}
		return coerceValue(field.Type, value)
	}
	path := field.Path
	if path == "$" {
		path = ""
	}
	value, err := paths.Value(record, path)
	if err != nil {
		return nil, err
	}
	return coerceValue(field.Type, value)
}

func shapedValue(field manifest.FieldSpec, record map[string]any, parent Capture) (map[string]any, bool, error) {
	out := make(map[string]any, len(field.Shape))
	for name, path := range field.Shape {
		value, err := projectedPathValue(path, record, parent)
		if err != nil {
			if errors.Is(err, errs.ErrPathMissing) || errors.Is(err, errs.ErrPathNull) {
				continue
			}
			return nil, false, fmt.Errorf("%s: %w", path, err)
		}
		out[name] = value
	}
	return out, len(out) > 0, nil
}

func projectedPathValue(path string, record map[string]any, parent Capture) (any, error) {
	if key, ok := capturedKey(path, parent); ok {
		return capturedValue(path, key, parent)
	}
	if path == "$" {
		path = ""
	}
	return paths.Value(record, path)
}

func coerceValue(fieldType string, value any) (any, error) {
	switch fieldType {
	case "string", "date", "time", "timestamp", "timestamptz", "uuid", "decimal":
		return scalarString(value)
	case "json_string":
		if text, ok := scalar.String(value); ok {
			return text, nil
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, fmt.Errorf("encode JSON string: %w", err)
		}
		return string(encoded), nil
	case "bool":
		if b, ok := value.(bool); ok {
			return b, nil
		}
		if s, ok := value.(string); ok {
			return strconv.ParseBool(s)
		}
		return nil, fmt.Errorf("%w: expected bool, got %T", errs.ErrPathType, value)
	case "int16", "int32", "int64":
		return scalarInt(value)
	case "float32", "float64":
		return scalarFloat(value)
	case "json":
		return value, nil
	default:
		return value, nil
	}
}

func scalarString(value any) (string, error) {
	if text, ok := scalar.String(value); ok {
		return text, nil
	}
	return "", fmt.Errorf("%w: expected scalar, got %T", errs.ErrPathType, value)
}

func scalarInt(value any) (int64, error) {
	switch v := value.(type) {
	case json.Number:
		return scalar.NumberInt64(v)
	case int:
		return int64(v), nil
	case int64:
		return v, nil
	case float64:
		i := int64(v)
		if float64(i) != v {
			return 0, fmt.Errorf("%w: number %v is not an integer", errs.ErrPathType, v)
		}
		return i, nil
	case string:
		return strconv.ParseInt(v, 10, 64)
	default:
		return 0, fmt.Errorf("%w: expected integer, got %T", errs.ErrPathType, value)
	}
}

func scalarFloat(value any) (float64, error) {
	switch v := value.(type) {
	case json.Number:
		return v.Float64()
	case int:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case float64:
		return v, nil
	case string:
		return strconv.ParseFloat(v, 64)
	default:
		return 0, fmt.Errorf("%w: expected float, got %T", errs.ErrPathType, value)
	}
}

func logicalType(fieldType string) rowmodel.LogicalType {
	switch fieldType {
	case "bool":
		return rowmodel.LogicalBool
	case "int16":
		return rowmodel.LogicalInt16
	case "int32":
		return rowmodel.LogicalInt32
	case "int64":
		return rowmodel.LogicalInt64
	case "float32":
		return rowmodel.LogicalFloat32
	case "float64":
		return rowmodel.LogicalFloat64
	case "decimal":
		return rowmodel.LogicalDecimal
	case "date":
		return rowmodel.LogicalDate
	case "time":
		return rowmodel.LogicalTime
	case "timestamp":
		return rowmodel.LogicalTimestamp
	case "timestamptz":
		return rowmodel.LogicalTimestampTZ
	case "json":
		return rowmodel.LogicalJSON
	case "uuid":
		return rowmodel.LogicalUUID
	default:
		return rowmodel.LogicalString
	}
}
