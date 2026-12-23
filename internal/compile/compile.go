// Package compile turns a stored pipeline into per-route run requests. It is
// the shared half of run intake: the server compiles for manual RunPipeline
// calls and the scheduler compiles for cron fires. Errors carry sentinels
// (filament.ErrNotFound, ErrPrecondition, ErrInvalid) instead of transport
// codes; callers map them to their own surface.
package compile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"google.golang.org/protobuf/types/known/structpb"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
)

// ErrPrecondition marks a pipeline that exists but cannot run: it or a
// connection it references is deleted, or it has no version yet.
var ErrPrecondition = errors.New("pipeline not runnable")

// ErrInvalid marks a pipeline definition the compiler rejects: edges with
// conflicting read modes, write modes, or cursors; references to missing
// nodes or connections; or a node overlay that violates field scopes.
var ErrInvalid = errors.New("invalid pipeline")

// Compiler collapses a pipeline's current version into ready-to-submit run
// requests.
type Compiler struct {
	Store   filament.DataStore
	Worker  filament.Worker
	Secrets filament.Secrets
}

// CompiledRun is one route's ready-to-submit admission, keyed by its canvas edge.
type CompiledRun struct {
	Edge       string
	Submission filament.RunSubmission
}

// RunOptionOverrides is a start's run options plus the optional fail_on_error
// override. Compile resolves the override against the pipeline's setting.
type RunOptionOverrides struct {
	Options     filament.RunOptions
	FailOnError *bool
}

// Compile loads the pipeline's current version and collapses its edges into
// per-route run requests. token salts each route's idempotency key. workerCfg
// overrides the pipeline's own worker configuration field by field for this
// call only; the resolved result is stamped onto every request, so a later edit
// to the pipeline cannot reshape a run already requested. A non-empty resources
// limits a bounded run to those resources; routes left with none do not run.
func (c *Compiler) Compile(ctx context.Context, tenant filament.TenantID, pipelineID, token string, overrides RunOptionOverrides, scheduleID filament.ScheduleID, workerCfg filament.WorkerConfiguration, resources, resync []string) ([]CompiledRun, error) {
	options := overrides.Options
	pipeline, version, execution, err := c.loadRunnable(ctx, tenant, pipelineID, options.Execution)
	if err != nil {
		return nil, err
	}
	options = pipelineOptions(options, pipeline, overrides.FailOnError, execution)
	worker, err := resolveWorkerConfiguration(workerCfg, pipeline)
	if err != nil {
		return nil, err
	}
	if options.Execution == filament.ExecutionContinuous {
		if scheduleID != "" {
			return nil, fmt.Errorf("%w: continuous execution cannot use cron schedules", ErrInvalid)
		}
		if len(resources) > 0 {
			return nil, fmt.Errorf("%w: continuous runs read every routed resource", ErrInvalid)
		}
		return c.compileContinuous(ctx, tenant, pipeline, version, token, options, worker, resync)
	}
	nodes, connections, err := c.loadGraphConnections(ctx, tenant, version.GetGraph())
	if err != nil {
		return nil, err
	}
	groups, err := c.boundedGroups(ctx, tenant, version.GetGraph().GetEdges(), nodes, connections, resync)
	if err != nil {
		return nil, err
	}
	groups, fullRoutes, err := subsetGroups(groups, resources, resync)
	if err != nil {
		return nil, err
	}
	compiled := make([]CompiledRun, 0, len(groups))
	for _, group := range groups {
		key := group.key
		resources, selectors := routeResources(group)
		sourceRef, err := c.resolveNodeRef(ctx, group.source, connections)
		if err != nil {
			return nil, err
		}
		sinkRef, err := c.resolveSinkRef(ctx, group, connections)
		if err != nil {
			return nil, err
		}
		sourceSpec, err := c.Worker.SourceSpec(ctx, sourceRef.Connector)
		if err != nil {
			return nil, err
		}
		cdc := filament.ReplicationFor(sourceSpec, filament.NewConfig(sourceRef.Config)) == filament.ReplicationCDC
		routeOptions := options
		if cdc {
			// A change stream cannot isolate a resource, so its route stops.
			routeOptions.IsolateResourceFailures = false
		}
		if cdc && fullRoutes != nil && isPartialRoute(group, fullRoutes[key]) {
			return nil, fmt.Errorf("%w: route %s reads a change stream, so it runs all of its resources", ErrInvalid, key)
		}
		ingestionTypes, err := compileIngestionTypes(group, cdc)
		if err != nil {
			return nil, err
		}
		transformDef, err := transformDefinition(group)
		if err != nil {
			return nil, err
		}
		request := filament.RunRequest{
			Tenant:             tenant,
			PipelineID:         pipeline.GetId(),
			PipelineVersionID:  version.GetId(),
			IdempotencyKey:     fmt.Sprintf("%s:%s:%s", pipeline.GetId(), token, key),
			Source:             sourceRef,
			Sink:               sinkRef,
			SourceConnectionID: group.source.GetConnectionId(),
			SinkConnectionID:   group.sink.GetConnectionId(),
			Resources:          resources,
			Selectors:          selectors,
			PendingTables:      group.pending, SchemaReviews: group.reviews,
			IngestionTypes:      ingestionTypes,
			WritePolicies:       destinationWritePolicies(group),
			CheckpointRoute:     key,
			CursorConfigs:       group.cursorConfigs(),
			Columns:             routeSelection(group.columns()),
			Partitions:          routeSelection(group.partitions()),
			SinkConfigs:         routeSinkConfigs(group.sinkConfigs()),
			Resync:              routeResync(group, resync),
			Options:             routeOptions,
			ScheduleID:          scheduleID,
			WorkerConfiguration: worker,
			Transform:           transformDef,
		}
		stream, err := c.planBoundedRoute(ctx, &request, group, connections, sourceSpec, cdc)
		if err != nil {
			return nil, err
		}
		compiled = append(compiled, CompiledRun{Edge: key, Submission: filament.RunSubmission{Request: request, DesiredReplicationStream: stream}})
	}
	return compiled, nil
}

// pipelineOptions stamps the settings a run takes from its pipeline onto its
// options, with the execution mode the run resolved to.
func pipelineOptions(options filament.RunOptions, pipeline *ingestionv1.Pipeline, failOnError *bool, execution filament.ExecutionMode) filament.RunOptions {
	options.Execution = execution
	options.DrainToHead = false
	options.IsolateResourceFailures = isolatesResourceFailures(pipeline, failOnError, execution)
	options.DisableConformance = pipeline.GetDisableConformance()
	return options
}

// isolatesResourceFailures resolves fail_on_error for a run: the run's
// override when present, the pipeline's saved setting otherwise. A pipeline
// without the setting isolates. Continuous runs never isolate.
func isolatesResourceFailures(pipeline *ingestionv1.Pipeline, override *bool, execution filament.ExecutionMode) bool {
	if execution == filament.ExecutionContinuous {
		return false
	}
	if override != nil {
		return !*override
	}
	return !pipeline.GetFailOnError()
}

// loadRunnable loads a pipeline that can run and its current version, and
// resolves the execution mode the run will use.
func (c *Compiler) loadRunnable(ctx context.Context, tenant filament.TenantID, pipelineID string, execution filament.ExecutionMode) (*ingestionv1.Pipeline, *ingestionv1.PipelineVersion, filament.ExecutionMode, error) {
	pipeline, err := c.Store.LoadPipeline(ctx, tenant, pipelineID)
	if err != nil {
		return nil, nil, "", fmt.Errorf("load pipeline %q: %w", pipelineID, err)
	}
	if pipeline.GetDeletedAt() != 0 {
		return nil, nil, "", fmt.Errorf("%w: pipeline %q is deleted", ErrPrecondition, pipeline.GetId())
	}
	execution, err = resolveExecution(pipeline.GetExecutionMode(), execution)
	if err != nil {
		return nil, nil, "", err
	}
	if execution == filament.ExecutionContinuous {
		if _, ok := c.Store.(filament.ContinuousRunStore); !ok {
			return nil, nil, "", fmt.Errorf("%w: %w", ErrPrecondition, filament.ErrContinuousDisabled)
		}
	}
	version, err := c.Store.LoadPipelineVersion(ctx, tenant, pipeline.GetId(), 0)
	if errors.Is(err, filament.ErrNotFound) {
		return nil, nil, "", fmt.Errorf("%w: pipeline %q has no version", ErrPrecondition, pipeline.GetId())
	}
	if err != nil {
		return nil, nil, "", fmt.Errorf("load pipeline version: %w", err)
	}
	return pipeline, version, execution, nil
}

// validateResync rejects a resync of a resource no route selects.
func validateResync(groups []*routeGroup, resync []string) error {
	for _, resource := range resync {
		known := false
		for _, group := range groups {
			resources, _ := routeResources(group)
			if slices.Contains(resources, resource) {
				known = true
				break
			}
		}
		if !known {
			return fmt.Errorf("%w: resync names %q, which no route selects", ErrInvalid, resource)
		}
	}
	return nil
}

// validateResources rejects a subset that names a resource no route selects,
// or that leaves out a resource it asks to resync.
func validateResources(groups []*routeGroup, resources, resync []string) error {
	for _, resource := range resources {
		known := slices.ContainsFunc(groups, func(group *routeGroup) bool {
			selected, _ := routeResources(group)
			return slices.Contains(selected, resource)
		})
		if !known {
			return fmt.Errorf("%w: resources names %q, which no route selects", ErrInvalid, resource)
		}
	}
	for _, resource := range resync {
		if !slices.Contains(resources, resource) {
			return fmt.Errorf("%w: resync names %q, which this run does not include", ErrInvalid, resource)
		}
	}
	return nil
}

// subsetGroups narrows a bounded run's routes to the named resources, leaving
// out a route that names none of them, and returns the full grouping by route
// key, so a partial change-stream route can be rejected. With no resources it
// returns groups unchanged and a nil map.
func subsetGroups(groups []*routeGroup, resources, resync []string) ([]*routeGroup, map[string]*routeGroup, error) {
	if len(resources) == 0 {
		return groups, nil, nil
	}
	if err := validateResources(groups, resources, resync); err != nil {
		return nil, nil, err
	}
	full := make(map[string]*routeGroup, len(groups))
	var selected []*routeGroup
	for _, group := range groups {
		full[group.key] = group
		if narrowed := group.narrow(resources); len(narrowed.tables) > 0 {
			selected = append(selected, narrowed)
		}
	}
	return selected, full, nil
}

// isPartialRoute reports whether a subset run reads fewer of a route's
// resources than the route selects.
func isPartialRoute(subset, full *routeGroup) bool {
	selected, _ := routeResources(subset)
	all, _ := routeResources(full)
	return full.all() || !slices.Equal(selected, all)
}

// routeResync returns the resync names this route selects, or nil.
func routeResync(group *routeGroup, resync []string) []string {
	resources, _ := routeResources(group)
	var out []string
	for _, resource := range resync {
		if slices.Contains(resources, resource) {
			out = append(out, resource)
		}
	}
	return out
}

// routeSelection returns a route's per-resource column or partition
// selections, or nil when no resource narrows its read, so requests without a
// selection stay unchanged.
func routeSelection(selection map[string][]string) map[string][]string {
	if len(selection) == 0 {
		return nil
	}
	return selection
}

// resolveSinkRef resolves a route's sink node and checks the route's
// per-resource sink config against the fields that sink declares
// resource-scoped.
func (c *Compiler) resolveSinkRef(ctx context.Context, group *routeGroup, connections map[string]filament.Connection) (filament.Ref, error) {
	sinkRef, err := c.resolveNodeRef(ctx, group.sink, connections)
	configs := group.sinkConfigs()
	if err != nil || len(configs) == 0 {
		return sinkRef, err
	}
	schema, err := c.schemaFor(ctx, filament.ConnectorKindSink, sinkRef.Connector)
	if err != nil {
		return filament.Ref{}, err
	}
	if err := ValidateResourceConfigs(schema, configs); err != nil {
		return filament.Ref{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return sinkRef, nil
}

func routeSinkConfigs(configs map[string]map[string]any) map[string]map[string]any {
	if len(configs) == 0 {
		return nil
	}
	return configs
}

func routeResources(group *routeGroup) (resources, selectors []string) {
	if group.all() {
		return nil, nil
	}
	for resource, table := range group.tables {
		if table.named {
			resources = append(resources, resource)
			selectors = append(selectors, table.selector)
		}
	}
	slices.Sort(resources)
	slices.Sort(selectors)
	return resources, slices.Compact(selectors)
}

func cdcIngestionFor(writeMode filament.WriteMode) filament.IngestionType {
	if writeMode == filament.WriteMerge {
		return filament.IngestionCDCMerge
	}
	return filament.IngestionCDCAppend
}

func compileIngestionTypes(group *routeGroup, cdc bool) (map[string]filament.IngestionType, error) {
	types := make(map[string]filament.IngestionType, len(group.tables))
	if cdc {
		writeMode, err := group.routeWriteMode()
		if err != nil {
			return nil, err
		}
		for resource, table := range group.tables {
			if table.named {
				types[resource] = cdcIngestionFor(writeMode)
			}
		}
		return types, nil
	}
	for resource, table := range group.tables {
		if !table.named {
			continue
		}
		ingestionType, err := filament.IngestionFor(table.readMode, table.writeMode)
		if err != nil {
			return nil, err
		}
		types[resource] = ingestionType
	}
	return types, nil
}

// resolveNodeRef builds the run-time Ref for a pipeline node from the reusable
// Connection it references, with the node's config/secret_refs shallow-merged
// on top as the PIPELINE overlay (node keys win). connection_id is required.
// It rejects an overlay that tries to set a CONNECTION-scoped field.
func (c *Compiler) resolveNodeRef(ctx context.Context, node *ingestionv1.PipelineNode, connections map[string]filament.Connection) (filament.Ref, error) {
	conn, ok := connections[node.GetConnectionId()]
	if !ok {
		return filament.Ref{}, fmt.Errorf("%w: node %q references missing connection %q", ErrInvalid, node.GetId(), node.GetConnectionId())
	}
	overlay := structMap(node.GetConfig())
	schema, err := c.schemaFor(ctx, conn.Kind, conn.Connector)
	switch {
	case err == nil:
		if err := ValidateOverlayConfig(schema, overlay); err != nil {
			return filament.Ref{}, fmt.Errorf("%w: node %q: %v", ErrInvalid, node.GetId(), err)
		}
		if err := ValidateOverlaySecretRefs(schema, node.GetSecretRefs()); err != nil {
			return filament.Ref{}, fmt.Errorf("%w: node %q: %v", ErrInvalid, node.GetId(), err)
		}
	case len(node.GetSecretRefs()) > 0 || len(overlay) > 0:
		// Without the schema there is no telling which fields a node may set.
		return filament.Ref{}, fmt.Errorf("%w: node %q: node config and secret refs need the connector schema: %v", ErrInvalid, node.GetId(), err)
	}
	return filament.Ref{
		Connector:  conn.Connector,
		Config:     MergeConfig(conn.Config, overlay),
		SecretRefs: mergeStrings(conn.SecretRefs, node.GetSecretRefs()),
	}, nil
}

// schemaFor resolves a connector's config schema by kind + name from the
// worker's specs.
func (c *Compiler) schemaFor(ctx context.Context, kind filament.ConnectorKind, connector string) (filament.ConfigSchema, error) {
	switch kind {
	case filament.ConnectorKindSource:
		spec, err := c.Worker.SourceSpec(ctx, connector)
		if err != nil {
			return filament.ConfigSchema{}, err
		}
		return spec.Config, nil
	case filament.ConnectorKindSink:
		spec, err := c.Worker.SinkSpec(ctx, connector)
		if err != nil {
			return filament.ConfigSchema{}, err
		}
		return spec.Config, nil
	default:
		return filament.ConfigSchema{}, fmt.Errorf("connector kind is required")
	}
}

// MergeConfig shallow-merges overlay over base; overlay keys win. base is not
// mutated.
func MergeConfig(base, overlay map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(overlay))
	maps.Copy(out, base)
	maps.Copy(out, overlay)
	return out
}

func mergeStrings(base, overlay map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(overlay))
	maps.Copy(out, base)
	maps.Copy(out, overlay)
	return out
}

func structMap(s *structpb.Struct) map[string]any {
	if s == nil {
		return map[string]any{}
	}
	return s.AsMap()
}

func (c *Compiler) loadGraphConnections(ctx context.Context, tenant filament.TenantID, graph *ingestionv1.PipelineGraph) (map[string]*ingestionv1.PipelineNode, map[string]filament.Connection, error) {
	nodes := map[string]*ingestionv1.PipelineNode{}
	connections := map[string]filament.Connection{}
	for _, node := range graph.GetNodes() {
		nodes[node.GetId()] = node
		if _, ok := connections[node.GetConnectionId()]; !ok {
			conn, err := c.Store.LoadConnection(ctx, tenant, node.GetConnectionId())
			if err != nil {
				return nil, nil, fmt.Errorf("load connection %q: %w", node.GetConnectionId(), err)
			}
			if conn.DeletedAt != 0 {
				return nil, nil, fmt.Errorf("%w: connection %q is deleted", ErrPrecondition, node.GetConnectionId())
			}
			connections[node.GetConnectionId()] = conn
		}
	}

	return nodes, connections, nil
}

func (c *Compiler) planBoundedRoute(ctx context.Context, req *filament.RunRequest, group *routeGroup, connections map[string]filament.Connection, source filament.ConnectorSpec, cdc bool) (*filament.ReplicationStream, error) {
	if !cdc {
		return nil, nil
	}
	if _, ok := c.Store.(filament.BoundedCDCStore); !ok {
		return nil, fmt.Errorf("%w: bounded CDC requires a datastore with durable stream admission", ErrPrecondition)
	}
	if source.Stream == nil || source.Stream.Input != filament.InputChanges {
		return nil, fmt.Errorf("%w: source %q does not support CDC streams", ErrPrecondition, req.Source.Connector)
	}
	sink, err := c.Worker.SinkSpec(ctx, req.Sink.Connector)
	if err != nil {
		return nil, err
	}
	if err := filament.ValidateContinuous(source, sink); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPrecondition, err)
	}
	req.Options.DrainToHead = true
	return c.planEpochRoute(ctx, req, group, connections, source, sink)
}
