package server

import (
	"cmp"
	"context"
	"reflect"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

// savedConnectionConfig builds the config a request against a saved
// connection runs with: the saved config with the request's values laid over
// it. The saved secrets are filled in only while every connection field still
// matches the saved connection. Once the request changes one, the caller must
// supply the secrets again. A request that changes a connection field or
// supplies a secret reaches settings use on the connection does not cover, so
// it also needs update on the connection or create on connections.
func (a *Server) savedConnectionConfig(ctx context.Context, conn filament.Connection, kind ingestionv1.ConnectorKind, requested map[string]any) (map[string]any, error) {
	schema, err := a.schemaFor(ctx, kind, conn.Connector)
	if err != nil {
		// Without the schema there is no telling which fields are safe to
		// change, so fail closed.
		return nil, connectorError(err)
	}
	base := cloneConfigMap(conn.Config)
	changed := changedConnectionField(schema, conn.Config, requested)
	if field := cmp.Or(changed, suppliedSecretField(schema, requested)); field != "" {
		if err := a.requireConnectionChange(ctx, conn.ID, field); err != nil {
			return nil, err
		}
	}
	if changed == "" {
		if err := a.resolveConnectionSecrets(ctx, conn, base); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
	}
	return overlayConfig(base, requested), nil
}

// suppliedSecretField returns the first secret field the request gives a
// value, or "". A secret can hold an endpoint, such as a DSN, so supplying one
// counts as a change. A malformed secret counts too.
func suppliedSecretField(schema filament.ConfigSchema, requested map[string]any) string {
	secrets, err := extractSecretFields(schema.Fields, cloneConfigMap(requested), "", true)
	if err != nil {
		return "a secret"
	}
	if len(secrets) == 0 {
		return ""
	}
	return secrets[0].path
}

// changedConnectionField returns the first connection field a request
// changes when it is laid over the saved config, or "" when the request
// leaves every connection field as saved. It is for requests that override
// the saved config, where a blank or absent field means "not supplied".
func changedConnectionField(schema filament.ConfigSchema, saved, requested map[string]any) string {
	return changedConnectionFieldBetween(schema, saved, overlayConfig(saved, requested))
}

// changedPersistedConnectionField is changedConnectionField for an update
// whose config replaces the saved one: a field absent from next is compared at
// its schema default, because that is what the connection will use.
func changedPersistedConnectionField(schema filament.ConfigSchema, saved, next map[string]any) string {
	return changedConnectionFieldBetween(schema, saved, next)
}

// changedConnectionFieldBetween returns the first connection field whose value
// differs between two full configs, or "". Pipeline-scoped fields may change
// freely and secret fields are ignored; a field with no scope counts as a
// connection field, as it does for pipeline nodes. Absent and blank fields
// take their schema default and inactive branches are pruned, so an unchanged
// edit form compares equal.
func changedConnectionFieldBetween(schema filament.ConfigSchema, saved, next map[string]any) string {
	before := comparableConnectionConfig(schema, saved)
	after := comparableConnectionConfig(schema, next)
	pipeline, defaults := pipelineFieldsAndDefaults(schema)
	keys := make(map[string]bool, len(before)+len(after))
	for key := range before {
		keys[key] = true
	}
	for key := range after {
		keys[key] = true
	}
	for key := range keys {
		if pipeline[key] {
			continue
		}
		was, ok := before[key]
		if !ok {
			was = normalizeConfigValue(defaults[key])
		}
		now, ok := after[key]
		if !ok {
			now = normalizeConfigValue(defaults[key])
		}
		if !reflect.DeepEqual(was, now) {
			return key
		}
	}
	return ""
}

// comparableConnectionConfig is cfg canonicalized as it would be saved, with
// secret fields removed and values normalized to their JSON types.
func comparableConnectionConfig(schema filament.ConfigSchema, cfg map[string]any) map[string]any {
	out := cloneConfigMap(cfg)
	canonicalizeConnectionConfig(schema, out, nil)
	// Removing secrets is a side effect of extraction; an extraction error
	// only means a malformed secret value, which is ignored here either way.
	_, _ = extractSecretFields(schema.Fields, out, "", true)
	removeReadOnlyFields(schema.Fields, out)
	for key, value := range out {
		if text, ok := value.(string); ok && text == "" {
			delete(out, key) // blank means unset, as cfg.String reads it
			continue
		}
		out[key] = normalizeConfigValue(value)
	}
	return out
}

// removeReadOnlyFields drops the fields the server sets, which a caller cannot
// have changed and may leave out.
func removeReadOnlyFields(schema []filament.ConfigField, cfg map[string]any) {
	for _, field := range schema {
		if field.ReadOnly {
			delete(cfg, field.Name)
			continue
		}
		if nested, ok := cfg[field.Name].(map[string]any); ok {
			removeReadOnlyFields(field.Fields, nested)
		}
	}
}

// pipelineFieldsAndDefaults reports which top-level fields are pipeline
// scoped and each field's default. A name declared once per conditional
// branch is pipeline scoped only if every declaration is. A resource-scoped
// field is not a connection field either, so it counts as pipeline scoped.
func pipelineFieldsAndDefaults(schema filament.ConfigSchema) (map[string]bool, map[string]any) {
	pipeline := map[string]bool{}
	defaults := map[string]any{}
	for _, field := range schema.Fields {
		isPipeline := field.Scope.IsPipeline() || field.Scope == filament.ScopeResource
		if seen, ok := pipeline[field.Name]; ok {
			isPipeline = isPipeline && seen
		}
		pipeline[field.Name] = isPipeline
		if _, ok := defaults[field.Name]; !ok && field.Default != nil {
			defaults[field.Name] = field.Default
		}
	}
	return pipeline, defaults
}

// normalizeConfigValue converts v to the types a JSON round trip produces, so
// an int default compares equal to the float64 a request carries.
func normalizeConfigValue(v any) any {
	if v == nil {
		return nil
	}
	value, err := structpb.NewValue(v)
	if err != nil {
		return v
	}
	return value.AsInterface()
}
