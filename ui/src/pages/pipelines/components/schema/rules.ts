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

const getGraphPolicy = (graph: PipelineGraph | undefined) =>
  graph?.nodes
    .filter((node) => node.kind === ConnectorKind.SINK)
    .map(getNodePolicy)
    .find(isPolicyOn);

const isEdgeSupported = (edge: PipelineEdge, nodeIds: Set<PipelineNode["id"]>) =>
  nodeIds.has(edge.fromNode) && nodeIds.has(edge.toNode);

const getUnnamedSinkIds = (graph: PipelineGraph): Set<PipelineNode["id"]> =>
  new Set(graph.edges.filter((edge) => edge.resource === "").map((edge) => edge.toNode));

export const getPipelineSchemaRules = (graph: PipelineGraph | undefined): PipelineSchemaRules => {
  const edges = graph?.edges ?? [];
  const policy = getGraphPolicy(graph);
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

export const canReviewPipelineSchema = (
  graph: PipelineGraph,
  nodeIds: Set<PipelineNode["id"]>,
): boolean => graph.edges.every((edge) => !isEdgeSupported(edge, nodeIds) || edge.resource !== "");

export const hasPipelineSchemaGap = (
  graph: PipelineGraph,
  nodeIds: Set<PipelineNode["id"]>,
): boolean => {
  const { mode } = getPipelineSchemaRules(graph);
  if (mode === null) return false;
  const isAsking = mode === PipelineSchemaMode.ASK;
  const unnamedSinkIds = getUnnamedSinkIds(graph);
  const ruledSinkIds = new Set(
    graph.nodes.filter((node) => isPolicyOn(getNodePolicy(node))).map((node) => node.id),
  );
  return graph.edges.some(
    (edge) =>
      isEdgeSupported(edge, nodeIds) &&
      !(isAsking && unnamedSinkIds.has(edge.toNode)) &&
      (!ruledSinkIds.has(edge.toNode) || (isAsking && !edge.reviewSchema)),
  );
};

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

  const isAsking = mode === PipelineSchemaMode.ASK;
  const hasModeChange = mode !== getPipelineSchemaRules(graph).mode;
  const policy = hasModeChange ? PIPELINE_SCHEMA_MODE_TO_POLICY_MAP[mode] : getGraphPolicy(graph);
  const unnamedSinkIds = getUnnamedSinkIds(graph);
  const ruledSinkIds = new Set<PipelineNode["id"]>();
  for (const node of next.nodes) {
    if (node.kind !== ConnectorKind.SINK || !nodeIds.has(node.id)) continue;
    const isRuled = isPolicyOn(getNodePolicy(node));
    if (policy !== undefined && (hasModeChange || !isRuled)) {
      if (isAsking && unnamedSinkIds.has(node.id)) continue;
      node.config = { ...node.config, [PIPELINE_SCHEMA_POLICY_FIELD]: policy };
    }
    ruledSinkIds.add(node.id);
  }

  const edges = next.edges.filter(
    (edge) => isEdgeSupported(edge, nodeIds) && ruledSinkIds.has(edge.toNode),
  );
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

const getSiblingDiscovery = (
  baseGraph: PipelineGraph | undefined,
  fromNode: PipelineNode["id"],
): (Pick<PipelineEdge, "includePattern" | "reviewMatches"> & { tables: string[] }) | undefined => {
  const edges = (baseGraph?.edges ?? []).filter((edge) => edge.fromNode === fromNode);
  const pattern = edges.find((edge) => edge.includePattern);
  if (!pattern) return undefined;
  const route = getRouteKey(pattern);
  return {
    includePattern: pattern.includePattern,
    reviewMatches: pattern.reviewMatches,
    tables: [
      ...pattern.ignoredTables,
      ...edges.filter((edge) => getRouteKey(edge) === route).map((edge) => edge.resource),
    ],
  };
};

export const inheritPipelineSchemaRules = ({
  graph,
  baseGraph,
  nodeIds,
}: {
  graph: PipelineGraph;
  baseGraph: PipelineGraph | undefined;
  nodeIds: Set<PipelineNode["id"]>;
}): PipelineGraph => {
  const { mode, isHourly } = getPipelineSchemaRules(baseGraph);
  const policy = getGraphPolicy(baseGraph);
  if (mode === null || policy === undefined) return graph;

  const next = clone(PipelineGraphSchema, graph);
  const isAsking = mode === PipelineSchemaMode.ASK;
  const unnamedSinkIds = getUnnamedSinkIds(next);
  const baseRoutes = new Set(baseGraph?.edges.map(getRouteKey));
  const added = next.edges.filter(
    (edge) =>
      isEdgeSupported(edge, nodeIds) &&
      !baseRoutes.has(getRouteKey(edge)) &&
      !(isAsking && unnamedSinkIds.has(edge.toNode)),
  );

  for (const [first, ...rest] of groupBy(added, getRouteKey).values()) {
    if (!first) continue;
    const routeEdges = [first, ...rest];
    const sink = next.nodes.find((node) => node.id === first.toNode);
    if (sink && !isPolicyOn(getNodePolicy(sink))) {
      sink.config = { ...sink.config, [PIPELINE_SCHEMA_POLICY_FIELD]: policy };
    }
    for (const edge of routeEdges) {
      edge.reviewSchema = isAsking;
      edge.hourlySchemaCheck = isHourly;
    }

    const discovery = getSiblingDiscovery(baseGraph, first.fromNode);
    const selected = new Set(routeEdges.map((edge) => edge.resource));
    if (!discovery || selected.has("")) continue;
    first.includePattern = discovery.includePattern;
    first.reviewMatches = discovery.reviewMatches;
    first.ignoredTables = discovery.tables.filter((table) => !selected.has(table));
  }
  return next;
};
