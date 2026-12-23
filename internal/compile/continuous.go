package compile

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/galaxy-io/filament"
	ingestionv1 "github.com/galaxy-io/filament/api/ingestion/v1"
	"github.com/galaxy-io/filament/internal/continuity"
)

func (c *Compiler) compileContinuous(ctx context.Context, tenant filament.TenantID, p *ingestionv1.Pipeline, v *ingestionv1.PipelineVersion, token string, options filament.RunOptions, worker filament.WorkerConfiguration, resync []string) ([]CompiledRun, error) {
	if v.GetGraph() == nil {
		return nil, fmt.Errorf("%w: continuous pipeline needs a graph", ErrInvalid)
	}
	graph := proto.Clone(v.GetGraph()).(*ingestionv1.PipelineGraph)
	nodes, connections, err := c.loadContinuousNodes(ctx, tenant, graph)
	if err != nil {
		return nil, err
	}
	groups, err := c.continuousGroups(ctx, tenant, graph, nodes, connections)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, fmt.Errorf("%w: continuous pipeline needs a route", ErrInvalid)
	}
	if err := validateResync(groups, resync); err != nil {
		return nil, err
	}
	var out []CompiledRun
	for _, group := range groups {
		if connections[group.source.ConnectionId].Kind != filament.ConnectorKindSource || connections[group.sink.ConnectionId].Kind != filament.ConnectorKindSink {
			return nil, fmt.Errorf("%w: route must connect a source to a sink", ErrInvalid)
		}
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
		sinkSpec, err := c.Worker.SinkSpec(ctx, sinkRef.Connector)
		if err != nil {
			return nil, err
		}
		if err := filament.ValidateContinuous(sourceSpec, sinkSpec); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPrecondition, err)
		}
		group.key = ContinuousRouteKey(sourceSpec, group.key)
		transformDef, err := transformDefinition(group)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		if err := validateContinuousResync(sourceSpec, sourceRef, routeResync(group, resync)); err != nil {
			return nil, err
		}
		resources, _ := routeResources(group)
		request := filament.RunRequest{Tenant: tenant, PipelineID: p.Id, PipelineVersionID: v.Id, IdempotencyKey: fmt.Sprintf("%s:%s:%s", p.Id, token, group.key), Source: sourceRef, Sink: sinkRef, SourceConnectionID: group.source.ConnectionId, SinkConnectionID: group.sink.ConnectionId, Resources: resources, PendingTables: group.pending, SchemaReviews: group.reviews, Columns: routeSelection(group.columns()), Partitions: routeSelection(group.partitions()), SinkConfigs: routeSinkConfigs(group.sinkConfigs()), Resync: routeResync(group, resync), CheckpointRoute: group.key, Options: options, WorkerConfiguration: worker, Transform: transformDef}
		desired, err := c.planEpochRoute(ctx, &request, group, connections, sourceSpec, sinkSpec)
		if err != nil {
			return nil, err
		}
		applyContinuousDestinations(request.WritePolicies, graph.Edges, group)
		out = append(out, CompiledRun{Edge: group.key, Submission: filament.RunSubmission{DesiredReplicationStream: desired, Request: request}})
	}
	return out, nil
}

// Freeze selection before admission. A running lease never changes membership.
func (c *Compiler) continuousGroups(ctx context.Context, tenant filament.TenantID, graph *ingestionv1.PipelineGraph, nodes map[string]*ingestionv1.PipelineNode, connections map[string]filament.Connection) ([]*routeGroup, error) {
	edges, err := c.executionEdges(ctx, graph.Edges, nodes, connections, filament.ExecutionContinuous)
	if err != nil {
		return nil, err
	}
	pending := map[string][]string{}
	graph.Edges, err = c.expandTables(ctx, tenant, pending, edges, nodes, connections)
	if err != nil {
		return nil, err
	}
	if err := normalizeContinuousEdges(graph.Edges); err != nil {
		return nil, err
	}
	groups, err := groupEdges(graph.Edges, nodes)
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		group.pending = pending[group.key]
	}
	return groups, nil
}

// loadContinuousNodes indexes a graph's nodes and loads the live connection
// behind each one.
func (c *Compiler) loadContinuousNodes(ctx context.Context, tenant filament.TenantID, graph *ingestionv1.PipelineGraph) (map[string]*ingestionv1.PipelineNode, map[string]filament.Connection, error) {
	nodes := map[string]*ingestionv1.PipelineNode{}
	connections := map[string]filament.Connection{}
	for _, n := range graph.Nodes {
		if n == nil || n.Id == "" || nodes[n.Id] != nil {
			return nil, nil, fmt.Errorf("%w: invalid or duplicate graph node", ErrInvalid)
		}
		nodes[n.Id] = n
		conn, err := c.Store.LoadConnection(ctx, tenant, n.ConnectionId)
		if err != nil {
			return nil, nil, err
		}
		if conn.DeletedAt != 0 {
			return nil, nil, fmt.Errorf("%w: deleted connection", ErrPrecondition)
		}
		connections[n.ConnectionId] = conn
	}
	return nodes, connections, nil
}

// planRouteContinuousWrite plans the one write a continuous route's stream
// lands with; its resources must agree on the write mode.
func planRouteContinuousWrite(source filament.ConnectorSpec, sink filament.SinkSpec, group *routeGroup) (filament.ContinuousWritePlan, error) {
	writeMode, err := group.routeWriteMode()
	if err != nil {
		return filament.ContinuousWritePlan{}, err
	}
	plan, err := filament.PlanContinuousWrite(source, sink, writeMode)
	if err != nil {
		return filament.ContinuousWritePlan{}, fmt.Errorf("%w: %v", ErrPrecondition, err)
	}
	return plan, nil
}

// PlanContinuousSource delegates provider config and fixed membership to the
// source planner. API validation and run compilation use this same pure path.
func PlanContinuousSource(ctx context.Context, w filament.Worker, ref filament.Ref, resources []string, sourceConnectionID string) (filament.ReplicationStreamPlan, error) {
	return planContinuousSource(ctx, w, ref, resources, uuid.NewString(), sourceConnectionID)
}

func planContinuousSource(ctx context.Context, w filament.Worker, ref filament.Ref, resources []string, streamID, sourceConnectionID string) (filament.ReplicationStreamPlan, error) {
	plan, err := w.PlanReplicationStream(ctx, ref.Connector, filament.ReplicationStreamPlanningRequest{Execution: filament.ExecutionContinuous, ReplicationStreamID: streamID, SourceConnectionID: sourceConnectionID, Config: filament.NewConfig(ref.Config), Resources: resources})
	if errors.Is(err, filament.ErrUnsupported) {
		return filament.ReplicationStreamPlan{}, fmt.Errorf("%w: source cannot plan durable stream admission", ErrPrecondition)
	}
	if err != nil {
		return plan, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if plan.ConsumerName == "" || len(plan.Resources) == 0 {
		return plan, fmt.Errorf("%w: source must resolve a consumer and fixed resources", ErrInvalid)
	}
	plan.Resources = slices.Clone(plan.Resources)
	slices.Sort(plan.Resources)
	for i, r := range plan.Resources {
		if r == "" || (i > 0 && plan.Resources[i-1] == r) {
			return plan, fmt.Errorf("%w: invalid planned resources", ErrInvalid)
		}
	}
	if len(resources) > 0 {
		requested := slices.Clone(resources)
		slices.Sort(requested)
		if !slices.Equal(requested, plan.Resources) {
			return plan, fmt.Errorf("%w: source changed requested membership", ErrInvalid)
		}
	}
	return plan, nil
}

func normalizeContinuousEdges(edges []*ingestionv1.PipelineEdge) error {
	for _, e := range edges {
		if e == nil {
			return fmt.Errorf("%w: nil graph edge", ErrInvalid)
		}
		if e.Selector != "" && e.Selector != e.Resource {
			return fmt.Errorf("%w: continuous execution requires fixed resources, not selectors", ErrInvalid)
		}
		if e.ReadMode != ingestionv1.ReadMode_READ_MODE_UNSPECIFIED || len(e.Cursors) > 0 {
			return fmt.Errorf("%w: continuous execution does not accept bounded read modes or cursors", ErrInvalid)
		}
		if e.WriteMode == ingestionv1.WriteMode_WRITE_MODE_UNSPECIFIED {
			e.WriteMode = ingestionv1.WriteMode_WRITE_MODE_APPEND
		}
	}
	return nil
}

func continuousFingerprints(source, sink filament.Ref, sourceConfig, sinkConfig filament.ConfigSchema, write filament.ContinuousWritePlan, config map[string]any) (string, string, error) {
	legacy, err := continuityFingerprint(source, sink, write, config)
	if err != nil {
		return "", "", err
	}
	current, err := continuity.Fingerprint(continuity.Endpoint(source, sourceConfig), continuity.Endpoint(sink, sinkConfig), config, write)
	return current, legacy, err
}

// continuityFingerprint reproduces the original continuous hash solely to
// recognize existing streams during upgrade.
func continuityFingerprint(sourceRef, sinkRef filament.Ref, writePlan filament.ContinuousWritePlan, config map[string]any) (string, error) {
	raw, err := json.Marshal(struct {
		Source, Sink filament.Ref
		Mode         string
		Write        filament.ContinuousWritePlan
		Continuity   map[string]any
	}{sourceRef, sinkRef, "continuous", writePlan, config})
	if err != nil {
		return "", fmt.Errorf("%w: fingerprint stream: %v", ErrInvalid, err)
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:]), nil
}

// continuousIngestionTypes names what each resource of a change stream
// carries, so the runner shapes sink tables and lineage the way a bounded CDC
// run does. Append retains history; every other mode keeps the key. A message
// stream has no ingestion type.
func continuousIngestionTypes(sourceSpec filament.ConnectorSpec, sourceRef filament.Ref, resources []string, writeMode filament.WriteMode) map[string]filament.IngestionType {
	if filament.ReplicationFor(sourceSpec, filament.NewConfig(sourceRef.Config)) != filament.ReplicationCDC {
		return nil
	}
	ingestion := filament.IngestionCDCMerge
	if writeMode == filament.WriteAppend {
		ingestion = filament.IngestionCDCAppend
	}
	types := make(map[string]filament.IngestionType, len(resources))
	for _, resource := range resources {
		types[resource] = ingestion
	}
	return types
}

func continuousWritePolicies(resources []string, policy filament.WritePolicy) map[string]filament.WritePolicy {
	policies := make(map[string]filament.WritePolicy, len(resources))
	for _, resource := range resources {
		policy.Resource = resource
		policies[resource] = policy
	}
	return policies
}

func applyContinuousDestinations(policies map[string]filament.WritePolicy, edges []*ingestionv1.PipelineEdge, group *routeGroup) {
	for resource, policy := range policies {
		for _, edge := range edges {
			if edge.FromNode == group.from && edge.ToNode == group.to && edge.Resource == resource && edge.DestinationResource != "" {
				policy.DestinationResource = edge.DestinationResource
			}
		}
		policies[resource] = policy
	}
}

// validateContinuousResync rejects a resync on a continuous route whose source
// cannot read a resource again. Only a change data capture source snapshots a
// pending member. A message stream resumes from its certified position and
// leaves the member pending, so every epoch commit would fail.
func validateContinuousResync(spec filament.ConnectorSpec, ref filament.Ref, resync []string) error {
	if len(resync) == 0 || filament.ReplicationFor(spec, filament.NewConfig(ref.Config)) == filament.ReplicationCDC {
		return nil
	}
	return fmt.Errorf("%w: resync needs a change data capture source, %s streams cannot read a resource again", ErrInvalid, ref.Connector)
}

// planEpochRoute keeps the stream identity, membership and durability policy
// independent of whether the worker drains or keeps following the log.
func (c *Compiler) planEpochRoute(ctx context.Context, req *filament.RunRequest, group *routeGroup, connections map[string]filament.Connection, sourceSpec filament.ConnectorSpec, sinkSpec filament.SinkSpec) (*filament.ReplicationStream, error) {
	streamID := uuid.NewString()
	plan, err := planContinuousSource(ctx, c.Worker, req.Source, req.Resources, streamID, group.source.ConnectionId)
	if err != nil {
		return nil, err
	}
	req.Resources = plan.Resources
	writePlan, err := planRouteContinuousWrite(sourceSpec, sinkSpec, group)
	if err != nil {
		return nil, err
	}
	policies := continuousWritePolicies(req.Resources, writePlan.Policy)

	ingestionTypes := continuousIngestionTypes(sourceSpec, req.Source, req.Resources, writePlan.Policy.Capability.Mode)
	fingerprint, legacy, err := continuousFingerprints(req.Source, req.Sink, sourceSpec.Config, sinkSpec.Config, writePlan, plan.ContinuityConfig)
	if err != nil {
		return nil, fmt.Errorf("fingerprint continuous route %q: %w", group.key, err)
	}
	desired := &filament.ReplicationStream{ID: streamID, Tenant: req.Tenant, PipelineID: req.PipelineID, Route: group.key, SourceConnectionID: group.source.ConnectionId, SinkConnectionID: group.sink.ConnectionId, ConsumerName: plan.ConsumerName, ConsumerConfig: plan.ConsumerConfig, ContinuityFingerprint: fingerprint, LegacyFingerprint: legacy, CreatedFromPipelineVersionID: req.PipelineVersionID}

	for name, policy := range policies {
		policy.DestinationResource = req.WritePolicies[name].DestinationResource
		policies[name] = policy
	}
	req.WritePolicies, req.IngestionTypes = policies, ingestionTypes
	if sourceSpec.Stream.Input == filament.InputChanges {
		desired.LegacyCDC, err = c.legacyCheckpoint(ctx, *req, group, connections, sourceSpec.Config, sinkSpec.Config, plan.ContinuityConfig)
		if err != nil {
			return nil, err
		}
	}
	return desired, nil
}
