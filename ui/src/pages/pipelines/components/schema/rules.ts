import { clone, type MessageInitShape } from "@bufbuild/protobuf";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { Resource } from "@/gen/ingestion/v1/connectors_pb";
import {
  type PipelineEdge,
  type PipelineEdgeSchema,
  type PipelineGraph,
  PipelineGraphSchema,
  type PipelineNode,
} from "@/gen/ingestion/v1/pipelines_pb";

import {
  PIPELINE_SCHEMA_CONNECTORS,
  PIPELINE_SCHEMA_MATCH_ALL_PATTERN,
  PIPELINE_SCHEMA_MODE_TO_POLICY_MAP,
  PIPELINE_SCHEMA_POLICY_DISABLED,
  PIPELINE_SCHEMA_POLICY_FIELD,
} from "@/pages/pipelines/components/schema/constants";
import {
  PipelineSchemaMode,
  type PipelineSchemaRules,
} from "@/pages/pipelines/components/schema/types";

import { groupBy } from "@/utils/collections";

type PipelineSchemaEdgeFields = Pick<
  PipelineEdge,
  | "includePattern"
  | "reviewMatches"
  | "ignoredTables"
  | "reviewSchema"
  | "approvedChanges"
  | "rejectedChanges"
  | "keepLimits"
  | "retainColumns"
  | "columnTypes"
  | "hourlySchemaCheck"
>;

type PipelineEdgeInit = MessageInitShape<typeof PipelineEdgeSchema>;

const getRouteKey = (edge: Pick<PipelineEdgeInit, "fromNode" | "toNode">) =>
  `${edge.fromNode}|${edge.toNode}`;

const getNodePolicy = (node: PipelineNode) => node.config?.[PIPELINE_SCHEMA_POLICY_FIELD];

const isPolicyOn = (policy: ReturnType<typeof getNodePolicy>) =>
  typeof policy === "string" && policy !== "" && policy !== PIPELINE_SCHEMA_POLICY_DISABLED;

export const isPipelineSchemaConnector = (connector: Connection["connector"] | undefined) =>
  connector !== undefined && PIPELINE_SCHEMA_CONNECTORS.includes(connector);

export const getPipelineSchemaRules = (graph: PipelineGraph | undefined): PipelineSchemaRules => {
  const edges = graph?.edges ?? [];
  const policy = graph?.nodes
    .filter((node) => node.kind === ConnectorKind.SINK)
    .map(getNodePolicy)
    .find(isPolicyOn);
  const isHourly = edges.some((edge) => edge.hourlySchemaCheck);

  if (policy === undefined) return { mode: null, isHourly };
  if (policy === PIPELINE_SCHEMA_MODE_TO_POLICY_MAP[PipelineSchemaMode.NEVER]) {
    return { mode: PipelineSchemaMode.NEVER, isHourly };
  }
  return {
    mode: edges.some((edge) => edge.reviewSchema)
      ? PipelineSchemaMode.ASK
      : PipelineSchemaMode.AUTO,
    isHourly,
  };
};

export const hasPipelineSchemaDiscovery = (graph: PipelineGraph | undefined): boolean => {
  const edges = graph?.edges ?? [];
  const discovered = new Set(edges.filter((edge) => edge.includePattern).map(getRouteKey));
  return edges.every((edge) => discovered.has(getRouteKey(edge)));
};

export const isPipelineSchemaCheckable = (graph: PipelineGraph | undefined): boolean =>
  !!graph?.edges.length &&
  graph.edges.every((edge) => edge.resource !== "" && edge.transform === undefined);

export const applyPipelineSchemaRules = ({
  graph,
  rules,
  nodeIds,
  resources,
}: {
  graph: PipelineGraph;
  rules: PipelineSchemaRules;
  nodeIds: Set<PipelineNode["id"]>;
  resources: Resource["name"][];
}): PipelineGraph => {
  const { mode, isHourly } = rules;
  const next = clone(PipelineGraphSchema, graph);
  if (mode === null) return next;

  if (mode !== getPipelineSchemaRules(graph).mode) {
    for (const node of next.nodes) {
      if (node.kind !== ConnectorKind.SINK || !nodeIds.has(node.id)) continue;
      node.config = {
        ...node.config,
        [PIPELINE_SCHEMA_POLICY_FIELD]: PIPELINE_SCHEMA_MODE_TO_POLICY_MAP[mode],
      };
    }
  }

  const isAsking = mode === PipelineSchemaMode.ASK;
  const edges = next.edges.filter((edge) => nodeIds.has(edge.fromNode) && nodeIds.has(edge.toNode));
  for (const edge of edges) {
    edge.hourlySchemaCheck = isHourly;
    edge.reviewSchema = isAsking && edge.resource !== "";
    if (!isAsking) edge.rejectedChanges = {};
  }

  for (const routeEdges of groupBy(edges, getRouteKey).values()) {
    const [first] = routeEdges;
    if (!first || routeEdges.some((edge) => edge.includePattern || edge.resource === "")) continue;
    const selected = new Set(routeEdges.map((edge) => edge.resource));
    first.includePattern = PIPELINE_SCHEMA_MATCH_ALL_PATTERN;
    first.reviewMatches = true;
    first.ignoredTables = resources.filter((resource) => !selected.has(resource));
  }
  return next;
};

export const getPipelineSchemaEdgeFields = (
  edge: PipelineEdge | undefined,
): PipelineSchemaEdgeFields => ({
  includePattern: edge?.includePattern ?? "",
  reviewMatches: edge?.reviewMatches ?? false,
  ignoredTables: edge?.ignoredTables ?? [],
  reviewSchema: edge?.reviewSchema ?? false,
  approvedChanges: edge?.approvedChanges ?? {},
  rejectedChanges: edge?.rejectedChanges ?? {},
  keepLimits: edge?.keepLimits ?? [],
  retainColumns: edge?.retainColumns ?? [],
  columnTypes: edge?.columnTypes ?? {},
  hourlySchemaCheck: edge?.hourlySchemaCheck ?? false,
});

export const carryPipelineSchemaRules = <T extends PipelineEdgeInit>(
  edges: T[],
  baseGraph: PipelineGraph | undefined,
): T[] => {
  const next = edges.map((edge) => ({ ...edge }));
  const nextByRoute = groupBy(next, getRouteKey);

  for (const [route, baseEdges] of groupBy(baseGraph?.edges ?? [], getRouteKey)) {
    const routeEdges = nextByRoute.get(route);
    if (!routeEdges || routeEdges.some((edge) => !edge.resource)) continue;

    const baseResources = new Set(baseEdges.map((edge) => edge.resource));
    const added = routeEdges.filter((edge) => !baseResources.has(edge.resource ?? ""));
    for (const edge of added) {
      edge.reviewSchema = baseEdges.some((baseEdge) => baseEdge.reviewSchema);
      edge.hourlySchemaCheck = baseEdges.some((baseEdge) => baseEdge.hourlySchemaCheck);
    }

    const basePattern = baseEdges.find((edge) => edge.includePattern);
    const holder = routeEdges.find((edge) => edge.includePattern) ?? routeEdges[0];
    if (!basePattern || !holder) continue;
    const resources = new Set(routeEdges.map((edge) => edge.resource));
    const removed = baseEdges
      .map((edge) => edge.resource)
      .filter((resource) => !resources.has(resource));
    holder.includePattern ||= basePattern.includePattern;
    holder.reviewMatches ||= basePattern.reviewMatches;
    holder.ignoredTables = [...new Set([...basePattern.ignoredTables, ...removed])];
  }
  return next;
};
