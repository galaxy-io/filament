package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/compile"
	"github.com/galaxy-io/filament/internal/convert"
	"github.com/galaxy-io/filament/internal/streamrelease"
)

// Deleting a connection waits this long to release its replication consumers,
// and then this long to name the ones left.
const (
	connectionReleaseWait = 10 * time.Second
	connectionReportWait  = 5 * time.Second
)

// CreateConnection separates schema-declared secret fields from ordinary
// config, writes their values to the configured secret provider, and persists
// only opaque references alongside the non-secret config.
func (a *Server) CreateConnection(ctx context.Context, req *connect.Request[ingestionv1.CreateConnectionRequest]) (*connect.Response[ingestionv1.CreateConnectionResponse], error) {
	tenantID, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	tenant := string(tenantID)
	schema, err := a.schemaFor(ctx, req.Msg.GetKind(), req.Msg.GetConnector())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	connector := req.Msg.GetConnector()
	if req.Msg.GetKind() == ingestionv1.ConnectorKind_CONNECTOR_KIND_SOURCE {
		spec, err := a.worker.SourceSpec(ctx, connector)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		// Persist the concrete identity when a catalog default alias was used.
		connector = spec.Name
	}
	cfg, refs, err := submittedConnectionConfig(schema, req.Msg.GetConfig(), req.Msg.GetSecretRefs(), nil)
	if err != nil {
		return nil, err
	}
	if err := validateSecretRefTenant(refs, tenant); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// A new connection holds no secrets yet.
	if err := validateOwnedSecretRefs(refs, filament.Connection{Tenant: tenant}); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := compile.ValidateConnectionConfig(schema, cfg); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	effective := map[string]any{}
	if err := a.resolveConnectionSecrets(ctx, filament.Connection{ID: "new", Tenant: tenant, SecretRefs: refs}, effective); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	effective = overlayConfig(effective, cfg)
	if err := validateConfigSchema(schema, filament.NewConfig(effective)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := a.validateConnectionConnectorConfig(ctx, req.Msg.GetKind(), req.Msg.GetConnector(), filament.NewConfig(effective)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	id := uuid.NewString()
	written, err := a.storeSecretFields(ctx, schema, tenant, id, 1, cfg, refs, false)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	config, err := structpb.NewStruct(cfg)
	if err != nil {
		a.deleteSecretRefs(ctx, written)
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	conn, err := a.store.CreateConnection(ctx, filament.Connection{
		ID: id, Tenant: tenant, Kind: convert.ConnectorKindFromProto(req.Msg.GetKind()), Name: req.Msg.GetName(),
		Connector: connector, Config: config.AsMap(), SecretRefs: refs,
	})
	if err != nil {
		a.deleteSecretRefs(ctx, written)
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&ingestionv1.CreateConnectionResponse{Connection: a.connectionForResponse(ctx, conn)}), nil
}

// UpdateConnection applies changes to an existing connection, enforcing optimistic versioning.
func (a *Server) UpdateConnection(ctx context.Context, req *connect.Request[ingestionv1.UpdateConnectionRequest]) (*connect.Response[ingestionv1.UpdateConnectionResponse], error) {
	tenantID, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	tenant := string(tenantID)
	in := req.Msg.GetConnection()
	if in == nil || in.GetId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("connection.id is required"))
	}
	stored, err := a.store.LoadConnection(ctx, tenantID, in.GetId())
	if err != nil {
		if errors.Is(err, filament.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if err := validateConnectionUpdateTarget(stored, in); err != nil {
		return nil, err
	}
	schema, err := a.schemaFor(ctx, in.GetKind(), in.GetConnector())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	cfg, refs, err := submittedConnectionConfig(schema, in.GetConfig(), in.GetSecretRefs(), &stored)
	if err != nil {
		return nil, err
	}
	if err := compile.ValidateConnectionConfig(schema, cfg); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	// The submitted config replaces the stored one entirely, so validate
	// exactly what will be persisted by providing an empty map to populate
	effective := map[string]any{}
	if err := a.resolveConnectionSecrets(ctx, filament.Connection{ID: stored.ID, Tenant: stored.Tenant, SecretRefs: retainedSecretRefs(refs, cfg)}, effective); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	effective = overlayConfig(effective, cfg)
	canonicalizeConnectionConfig(schema, effective, cloneStrings(refs))
	if err := validateConfigSchema(schema, filament.NewConfig(effective)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := a.validateConnectionConnectorConfig(ctx, in.GetKind(), in.GetConnector(), filament.NewConfig(effective)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if stored.Kind == filament.ConnectorKindSource {
		spec, err := a.worker.SourceSpec(ctx, stored.Connector)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		before := filament.ReplicationFor(spec, filament.NewConfig(stored.Config))
		after := filament.ReplicationFor(spec, filament.NewConfig(cfg))
		if before != after {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("connection replication mode is immutable; create a new connection to change from %s to %s", before, after))
		}
	}
	disable, err := a.webhookEndpointToDisable(ctx, tenantID, stored, filament.NewConfig(cfg))
	if err != nil {
		return nil, err
	}
	// A newly submitted value gets a versioned ref. The old value remains active
	// until the optimistic connection update succeeds.
	written, err := a.storeSecretFields(ctx, schema, stored.Tenant, in.GetId(), in.GetVersion()+1, cfg, refs, true)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	config, err := structpb.NewStruct(cfg)
	if err != nil {
		a.deleteSecretRefs(ctx, written)
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	next := connectionFromProto(proto.Clone(in).(*ingestionv1.Connection))
	next.Config, next.SecretRefs = config.AsMap(), refs
	next.Tenant = tenant
	next, err = a.store.UpdateConnection(ctx, next)
	if err != nil {
		a.deleteSecretRefs(ctx, written)
		return nil, connect.NewError(connect.CodeAborted, err)
	}
	a.deleteReplacedSecretRefs(ctx, stored.SecretRefs, next.SecretRefs)
	if err := a.disableWebhookEndpoint(ctx, tenantID, disable); err != nil {
		return nil, err
	}
	return connect.NewResponse(&ingestionv1.UpdateConnectionResponse{Connection: a.connectionForResponse(ctx, next)}), nil
}

// submittedConnectionConfig returns the config and secret refs a request
// carries, canonical and with their key pairs settled. stored is the
// connection being updated, or nil for a new one. Key pairs settle after the
// saved-secret check, so a generated key whose ref that check drops is
// replaced with a new pair, which the caller could not have supplied again.
func submittedConnectionConfig(schema filament.ConfigSchema, config *structpb.Struct, secretRefs map[string]string, stored *filament.Connection) (map[string]any, map[string]string, error) {
	cfg := convert.StructMap(config)
	refs := cloneStrings(secretRefs)
	canonicalizeConnectionConfig(schema, cfg, refs)
	var saved map[string]any
	if stored != nil {
		if err := checkUpdatedSecretRefs(schema, *stored, cfg, refs); err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		saved = stored.Config
	}
	if _, err := prepareKeyPairs(schema.Fields, cfg, refs, saved, ""); err != nil {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return cfg, refs, nil
}

// validateConnectionUpdateTarget checks the persisted invariants that must
// hold before applying mutable connection fields.
func validateConnectionUpdateTarget(stored filament.Connection, in *ingestionv1.Connection) error {
	if stored.DeletedAt != 0 {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("connection %q is deleted", in.GetId()))
	}
	if stored.Version != in.GetVersion() {
		return connect.NewError(connect.CodeAborted, fmt.Errorf("connection %q version conflict: have %d, got %d", in.GetId(), stored.Version, in.GetVersion()))
	}
	if stored.Connector != in.GetConnector() {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("connection %q connector cannot change from %q to %q", in.GetId(), stored.Connector, in.GetConnector()))
	}
	if stored.Kind != convert.ConnectorKindFromProto(in.GetKind()) {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("connection %q kind cannot change", in.GetId()))
	}
	return nil
}

// GetConnection returns the connection with the requested ID.
func (a *Server) GetConnection(ctx context.Context, req *connect.Request[ingestionv1.GetConnectionRequest]) (*connect.Response[ingestionv1.GetConnectionResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := a.store.LoadConnection(ctx, tenant, req.Msg.GetId())
	if err != nil {
		if errors.Is(err, filament.ErrNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&ingestionv1.GetConnectionResponse{Connection: a.connectionForResponse(ctx, conn)}), nil
}

// ListConnections returns connections matching the request's tenant and kind filter.
func (a *Server) ListConnections(ctx context.Context, req *connect.Request[ingestionv1.ListConnectionsRequest]) (*connect.Response[ingestionv1.ListConnectionsResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	options, err := listOptionsOf(req.Msg.GetPagination(), req.Msg.GetSearch(), req.Msg.GetSorting(), map[ingestionv1.SortBy]string{
		ingestionv1.SortBy_SORT_BY_NAME:       "name",
		ingestionv1.SortBy_SORT_BY_CREATED_AT: "created_at",
		ingestionv1.SortBy_SORT_BY_UPDATED_AT: "updated_at",
	}, "id", false)
	if err != nil {
		return nil, err
	}
	connections, total, err := a.store.ListConnections(ctx, filament.ConnectionFilter{
		Tenant: string(tenant), Kind: convert.ConnectorKindFromProto(req.Msg.GetKind()),
		IncludeDeleted: req.Msg.GetIncludeDeleted(), ListOptions: options,
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := make([]*ingestionv1.Connection, len(connections))
	for i, c := range connections {
		out[i] = a.connectionForResponse(ctx, c)
	}
	return connect.NewResponse(&ingestionv1.ListConnectionsResponse{Connections: out, Pagination: paginationOf(req.Msg.GetPagination(), options, total)}), nil
}

func (a *Server) connectionForResponse(ctx context.Context, conn filament.Connection) *ingestionv1.Connection {
	conn.Config = cloneConfigMap(conn.Config)
	if schema, err := a.schemaFor(ctx, convert.ConnectorKindToProto(conn.Kind), conn.Connector); err == nil {
		canonicalizeConnectionConfig(schema, conn.Config, cloneStrings(conn.SecretRefs))
	}
	out := connectionToProto(conn)
	switch conn.Kind {
	case filament.ConnectorKindSource:
		spec, err := a.worker.SourceSpec(ctx, conn.Connector)
		if err != nil {
			return out
		}
		cfg := filament.NewConfig(conn.Config)
		out.Replication = convert.ReplicationToProto(filament.ReplicationFor(spec, cfg))
		out.ExecutionModes = a.connectionExecutionModes(spec, cfg)
	case filament.ConnectorKindSink:
		spec, err := a.worker.SinkSpec(ctx, conn.Connector)
		if err != nil {
			return out
		}
		out.ExecutionModes = a.sinkExecutionModes(spec)
	}
	return out
}

// DeleteConnection removes the connection with the requested ID.
func (a *Server) DeleteConnection(ctx context.Context, req *connect.Request[ingestionv1.DeleteConnectionRequest]) (*connect.Response[ingestionv1.DeleteConnectionResponse], error) {
	tenant, err := tenantFromContext(ctx)
	if err != nil {
		return nil, err
	}
	id := req.Msg.GetId()
	conn, loadErr := a.store.LoadConnection(ctx, tenant, id)
	if loadErr != nil && !errors.Is(loadErr, filament.ErrNotFound) {
		return nil, connect.NewError(connect.CodeInternal, loadErr)
	}
	var webhookSecretRefs []string
	if loadErr == nil && conn.Kind == filament.ConnectorKindSource && a.webhooks != nil {
		endpoint, err := a.webhooks.LoadWebhookEndpointForTenant(ctx, tenant, id)
		if err != nil && !errors.Is(err, filament.ErrNotFound) {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		if err == nil {
			webhookSecretRefs = endpoint.SecretRefs
		}
	}

	pipelines, _, err := a.store.ListPipelines(ctx, filament.PipelineFilter{Tenant: string(tenant)})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	for _, pipeline := range pipelines {
		version, err := a.store.LoadPipelineVersion(ctx, tenant, pipeline.GetId(), 0)
		if errors.Is(err, filament.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
		for _, node := range version.GetGraph().GetNodes() {
			if node.GetConnectionId() == id {
				return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("connection %q is in use by pipeline %q", id, pipeline.GetId()))
			}
		}
	}
	if loadErr == nil && conn.Kind == filament.ConnectorKindSource {
		a.releaseConnectionStreams(ctx, conn)
	}
	if err := a.store.DeleteConnection(ctx, tenant, id); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}

	if loadErr == nil {
		a.deleteSecretRefs(ctx, mapValues(conn.SecretRefs))
		a.deleteSecretRefs(ctx, webhookSecretRefs)
	}
	return connect.NewResponse(&ingestionv1.DeleteConnectionResponse{}), nil
}

// releaseConnectionStreams drops the consumers that replication streams hold
// on a source connection about to be deleted, since its credentials go with
// it. It is best effort: an unreachable source never blocks the delete, and
// every consumer left behind is logged by name.
func (a *Server) releaseConnectionStreams(ctx context.Context, conn filament.Connection) {
	tenant, id := filament.TenantID(conn.Tenant), conn.ID
	store, ok := a.store.(streamrelease.Store)
	if !ok {
		return
	}
	releaseCtx, cancel := context.WithTimeout(ctx, connectionReleaseWait)
	defer cancel()
	releaser := streamrelease.Releaser{Store: store, Worker: a.worker, Config: func(ctx context.Context, c filament.Connection) (map[string]any, error) {
		cfg := overlayConfig(c.Config, nil)
		return cfg, a.resolveConnectionSecrets(ctx, c, cfg)
	}}
	filter := filament.ReplicationStreamReleaseFilter{Tenant: tenant, SourceConnectionID: id}
	if _, err := store.RetireReleasableReplicationStreams(releaseCtx, filter); err != nil {
		a.warnUnreleased(id, "", err)
	}
	streams, err := store.ListUnreleasedReplicationStreams(releaseCtx, filter)
	if err != nil {
		a.warnUnreleased(id, "", err)
	}
	failures := map[string]error{}
	for _, stream := range streams {
		if _, err := releaser.Release(releaseCtx, stream); err != nil {
			failures[stream.ID] = err
		}
	}
	// What is left includes streams a run is reading and continuous ones. It
	// gets its own limit, so a release that used all of its time is still named.
	reportCtx, cancelReport := context.WithTimeout(ctx, connectionReportWait)
	defer cancelReport()
	left, err := store.ListConnectionReplicationStreams(reportCtx, tenant, id)
	if err != nil {
		a.warnUnreleased(id, "", err)
		return
	}
	if len(left) == 0 {
		return
	}
	if keeps, err := releaser.KeepsConsumers(reportCtx, conn.Connector); err == nil && !keeps {
		return
	}
	for _, stream := range left {
		cause, failed := failures[stream.ID]
		if !failed {
			cause = errStreamInUse
		}
		a.warnUnreleased(id, stream.ConsumerName, cause)
	}
}

var errStreamInUse = errors.New("its replication stream may still be in use")

func (a *Server) warnUnreleased(connectionID, consumer string, err error) {
	if a.log == nil {
		return
	}
	a.log.Warn("replication consumer may be left on a deleted connection's source; drop it by hand",
		filament.Field{Key: "event.name", Value: "server.connection.release_failed"},
		filament.Field{Key: "source_connection_id", Value: connectionID},
		filament.Field{Key: "consumer_name", Value: consumer},
		filament.Field{Key: "error", Value: err.Error()})
}

func (a *Server) storeSecretFields(ctx context.Context, schema filament.ConfigSchema, tenant, id string, version int64, cfg map[string]any, refs map[string]string, isUpdate bool) ([]string, error) {
	fields, err := extractSecretFields(schema.Fields, cfg, "", isUpdate)
	if err != nil {
		return nil, err
	}
	if len(fields) > 0 && a.secrets == nil {
		return nil, fmt.Errorf("secret field %q supplied but no secret provider is configured", fields[0].path)
	}

	written := make([]string, 0, len(fields))
	for _, field := range fields {
		// Concurrent saves and retries of the same connection version must not
		// reuse a failed attempt's secret or delete another attempt's value.
		ref := filament.ConnectionSecretRef(tenant, id, field.path, version) + "/" + uuid.NewString()
		secret := filament.Secret{
			Tenant: filament.TenantID(tenant),
			Value:  []byte(field.value),
			Meta:   map[string]string{"tenant": tenant, "connection": id, "field": field.path},
		}
		if err := a.secrets.Write(ctx, ref, secret); err != nil {
			a.deleteSecretRefs(ctx, append(written, ref))
			return nil, fmt.Errorf("store secret field %q: %w", field.path, err)
		}
		refs[field.path] = ref
		written = append(written, ref)
	}
	return written, nil
}

type extractedSecretField struct {
	path  string
	value string
}

// extractSecretFields removes schema-declared secret values from config and
// returns their dotted paths for storage. Objects left empty by extraction are
// removed as well, so secret-only containers are not persisted. On update, a
// blank value means not provided and the existing ref is kept; on create
// there is no existing ref, so a blank value on a required field is an error.
func extractSecretFields(schema []filament.ConfigField, cfg map[string]any, parent string, isUpdate bool) ([]extractedSecretField, error) {
	var secrets []extractedSecretField
	for _, field := range schema {
		path := joinConfigPath(parent, field.Name)
		if field.Type == filament.FieldSecret || field.Secret {
			value, present := cfg[field.Name]
			delete(cfg, field.Name) // plaintext must never reach the connection store
			if !present {
				continue
			}
			if field.Type == filament.FieldObject {
				object, ok := value.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("secret field %q must be an object", path)
				}
				encoded := ""
				if len(object) > 0 {
					raw, err := json.Marshal(object)
					if err != nil {
						return nil, fmt.Errorf("secret field %q: %w", path, err)
					}
					encoded = string(raw)
				}
				secrets = append(secrets, extractedSecretField{path: path, value: encoded})
				continue
			}
			s, ok := value.(string)
			if !ok {
				return nil, fmt.Errorf("secret field %q must be a string", path)
			}
			if s == "" {
				if !isUpdate && field.Required {
					return nil, fmt.Errorf("secret field %q is required", path)
				}
				continue
			}
			secrets = append(secrets, extractedSecretField{path: path, value: s})
			continue
		}

		nested, ok := cfg[field.Name].(map[string]any)
		if !ok || len(field.Fields) == 0 {
			continue
		}
		extracted, err := extractSecretFields(field.Fields, nested, path, isUpdate)
		if err != nil {
			return nil, err
		}
		secrets = append(secrets, extracted...)
		if len(nested) == 0 {
			delete(cfg, field.Name)
		}
	}
	return secrets, nil
}

// resolveConnectionSecrets reads each of the connection's secret refs and
// injects the plaintext value into cfg under the mapped field. Every ref is
// tenant-scoped first, so a connection can never read another tenant's secrets.
func (a *Server) resolveConnectionSecrets(ctx context.Context, conn filament.Connection, cfg map[string]any) error {
	if len(conn.SecretRefs) == 0 {
		return nil
	}
	if a.secrets == nil {
		return fmt.Errorf("connection %q has secret refs but no secret provider is configured", conn.ID)
	}
	for field, ref := range conn.SecretRefs {
		if err := filament.ValidateConnectionSecretRef(ref, filament.TenantID(conn.Tenant)); err != nil {
			return fmt.Errorf("resolve secret for field %q: %w", field, err)
		}
		secret, err := a.secrets.Read(ctx, ref)
		if err != nil {
			return fmt.Errorf("resolve secret %q for field %q: %w", ref, field, err)
		}
		setConfigPath(cfg, field, string(secret.Value))
	}
	return nil
}

// overlayConfig recursively merges overlay over base. A blank string at any
// depth means "not supplied" and defers to base, so an untouched secret field
// never clobbers a resolved value with "" inside a nested config object.
func overlayConfig(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	for k, v := range base {
		out[k] = cloneConfigValue(v)
	}
	for k, v := range overlay {
		if s, ok := v.(string); ok && s == "" {
			continue
		}
		if nestedOverlay, ok := v.(map[string]any); ok {
			if nestedBase, ok := out[k].(map[string]any); ok {
				out[k] = overlayConfig(nestedBase, nestedOverlay)
				continue
			}
			out[k] = overlayConfig(nil, nestedOverlay)
			continue
		}
		out[k] = cloneConfigValue(v)
	}
	return out
}

func cloneConfigMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = cloneConfigValue(value)
	}
	return out
}

func cloneConfigValue(value any) any {
	if nested, ok := value.(map[string]any); ok {
		return cloneConfigMap(nested)
	}
	return value
}

// canonicalizeConnectionConfig materializes the fields-first database selector
// and removes known fields from inactive conditional branches. A missing
// selector with an existing DSN remains URL mode for legacy connections.
func canonicalizeConnectionConfig(schema filament.ConfigSchema, cfg map[string]any, refs map[string]string) {
	if hasConfigField(schema.Fields, "connection_method") {
		if method, _ := cfg["connection_method"].(string); method == "" {
			if dsn, _ := cfg["dsn"].(string); dsn != "" || refs["dsn"] != "" {
				cfg["connection_method"] = "url"
			} else {
				cfg["connection_method"] = "fields"
			}
		}
	}
	pruneInactiveFields(schema.Fields, cfg, refs, "")
}

func hasConfigField(fields []filament.ConfigField, name string) bool {
	for _, field := range fields {
		if field.Name == name {
			return true
		}
	}
	return false
}

func pruneInactiveFields(fields []filament.ConfigField, cfg map[string]any, refs map[string]string, parent string) {
	config := filament.NewConfig(cfg)
	// A name may be declared once per conditional branch (e.g. one uri field
	// per catalog provider); it is inactive only when no declaration is visible.
	visible := make(map[string]bool, len(fields))
	for _, field := range fields {
		if fieldIsVisible(field, fields, config) {
			visible[field.Name] = true
		}
	}
	for _, field := range fields {
		path := joinConfigPath(parent, field.Name)
		if !visible[field.Name] {
			delete(cfg, field.Name)
			delete(refs, path)
			continue
		}
		if !fieldIsVisible(field, fields, config) {
			continue
		}
		nested, ok := cfg[field.Name].(map[string]any)
		if ok && len(field.Fields) > 0 {
			pruneInactiveFields(field.Fields, nested, refs, path)
		}
	}
}

func joinConfigPath(parent, field string) string {
	if parent == "" {
		return field
	}
	return parent + "." + field
}

func setConfigPath(cfg map[string]any, path string, value any) {
	parts := strings.Split(path, ".")
	current := cfg
	for _, part := range parts[:len(parts)-1] {
		nested, ok := current[part].(map[string]any)
		if !ok {
			nested = make(map[string]any)
			current[part] = nested
		}
		current = nested
	}
	current[parts[len(parts)-1]] = value
}

func (a *Server) deleteReplacedSecretRefs(ctx context.Context, old, next map[string]string) {
	for field, ref := range old {
		if next[field] != ref {
			a.deleteSecretRefs(ctx, []string{ref})
		}
	}
}

func (a *Server) deleteSecretRefs(ctx context.Context, refs []string) {
	if a.secrets == nil {
		return
	}
	for _, ref := range refs {
		// Only ever delete refs this server minted; never a caller-supplied ref
		// that might point at an env var or another store's key.
		if strings.HasPrefix(ref, filament.ConnectionSecretPrefix) {
			_ = a.secrets.Delete(ctx, ref)
		}
	}
}

// validateSecretRefTenant rejects any caller-supplied ref in the
// connection-managed namespace that names a different tenant, so a connection
// can never reference another tenant's secrets.
func validateSecretRefTenant(refs map[string]string, tenant string) error {
	for field, ref := range refs {
		if err := filament.ValidateConnectionSecretRef(ref, filament.TenantID(tenant)); err != nil {
			return fmt.Errorf("secret ref for field %q: %w", field, err)
		}
	}
	return nil
}

// checkUpdatedSecretRefs applies the secret-ref rules for an update of stored
// to cfg, dropping from refs any saved secret that may not carry over.
func checkUpdatedSecretRefs(schema filament.ConfigSchema, stored filament.Connection, cfg map[string]any, refs map[string]string) error {
	if err := validateSecretRefTenant(refs, stored.Tenant); err != nil {
		return err
	}
	if err := validateOwnedSecretRefs(refs, stored); err != nil {
		return err
	}
	// Saved secrets go with the saved connection settings. When the update
	// changes a connection field, keep only the secrets supplied again; a
	// saved one left blank is dropped rather than carried over. The config
	// replaces the saved one, so compare what will be persisted.
	// Environment-style refs name a variable the caller chose, not a saved
	// secret, so they stay.
	if changedPersistedConnectionField(schema, stored.Config, cfg) != "" {
		for field, ref := range retainedSecretRefs(refs, cfg) {
			if strings.HasPrefix(ref, filament.ConnectionSecretPrefix) {
				delete(refs, field)
			}
		}
	}
	return nil
}

// validateOwnedSecretRefs rejects a caller-supplied ref in the
// connection-managed namespace unless conn already holds it for that field and
// it was minted for that field of conn. The server mints every such ref as
// filament/<tenant>/<connection>/<field>/..., so any other is a different
// connection's or field's secret; checking the segments too catches one saved
// before this check existed. A new connection holds none. Refs outside the
// namespace are environment-style references the caller names directly and
// are not checked here.
func validateOwnedSecretRefs(refs map[string]string, conn filament.Connection) error {
	for field, ref := range refs {
		if !strings.HasPrefix(ref, filament.ConnectionSecretPrefix) {
			continue
		}
		minted := filament.ConnectionSecretPrefix + conn.Tenant + "/" + conn.ID + "/" + field + "/"
		if conn.SecretRefs[field] != ref || !strings.HasPrefix(ref, minted) {
			return fmt.Errorf("secret ref for field %q is not one this connection holds", field)
		}
	}
	return nil
}

func cloneStrings(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mapValues(in map[string]string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, v)
	}
	return out
}

// A supplied replacement does not depend on reading the old credential. This
// also permits recovery when a cloud OAuth update has an uncertain outcome.
func retainedSecretRefs(refs map[string]string, cfg map[string]any) map[string]string {
	retained := cloneStrings(refs)
	for field := range refs {
		var value any = cfg
		for _, part := range strings.Split(field, ".") {
			object, ok := value.(map[string]any)
			if !ok {
				value = nil
				break
			}
			value = object[part]
		}
		if replacement, ok := value.(string); ok && replacement != "" {
			delete(retained, field)
		}
	}
	return retained
}
