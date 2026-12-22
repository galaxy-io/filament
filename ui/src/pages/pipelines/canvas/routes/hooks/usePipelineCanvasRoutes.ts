import { useMemo } from "react";

import { isSearchMatch } from "@galaxy-io/dls/utils/search";

import { ExecutionMode, ReplicationMode } from "@/gen/ingestion/v1/common_pb";

import { PIPELINE_CANVAS_NODE_SINK_HANDLE_ID } from "@/pages/pipelines/canvas/constants";
import { getCanvasEdgeKey, getCanvasEdgeResource } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import { usePipelineCanvasSchemaChanges } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasSchemaChanges";
import { usePipelineCanvasValidation } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasValidation";
import { usePipelineCanvasState } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { PipelineCanvasRoute } from "@/pages/pipelines/canvas/routes/types";
import { getPipelineCanvasRouteGroupKey } from "@/pages/pipelines/canvas/routes/utils";
import type { CanvasEdge, CanvasNode } from "@/pages/pipelines/canvas/types";
import { PipelineCanvasValidationIssueKind } from "@/pages/pipelines/canvas/types";
import { getTransformStepCount } from "@/pages/pipelines/canvas/utils";
import {
  formatPipelineSchemaTableStatus,
  isPipelineSchemaTableAdded,
} from "@/pages/pipelines/components/schema/changes";
import type {
  PipelineSchemaChange,
  PipelineSchemaChangeGroup,
} from "@/pages/pipelines/components/schema/types";
import { usePipelineExecutionMode } from "@/pages/pipelines/hooks/usePipelineExecutionMode";

interface PipelineCanvasRoutesOptions {
  search: string;
  sinkIds: CanvasNode["id"][];
}

type PipelineCanvasRouteDraft = Omit<
  PipelineCanvasRoute,
  "groupIndex" | "groupSize" | "groupSchemaStatus"
> & { schemaChanges: PipelineSchemaChange[] };

const compareGroups = (
  left: PipelineCanvasRouteDraft[],
  right: PipelineCanvasRouteDraft[],
): number => {
  const leftIsInvalid = left.some((route) => route.isInvalid);
  const rightIsInvalid = right.some((route) => route.isInvalid);
  if (leftIsInvalid !== rightIsInvalid) return leftIsInvalid ? -1 : 1;
  const leftIsChanged = left.some((route) => route.schemaStatus);
  const rightIsChanged = right.some((route) => route.schemaStatus);
  if (leftIsChanged !== rightIsChanged) return leftIsChanged ? -1 : 1;
  return left[0].resource.localeCompare(right[0].resource);
};

const compareSinks = (left: PipelineCanvasRouteDraft, right: PipelineCanvasRouteDraft): number =>
  (left.sinkConnection?.name ?? left.edge.target).localeCompare(
    right.sinkConnection?.name ?? right.edge.target,
  );

const createDiscoveredEdge = ({
  id,
  fromNode,
  toNode,
  resource,
}: PipelineSchemaChangeGroup): CanvasEdge => ({
  id,
  source: fromNode,
  sourceHandle: resource,
  target: toNode,
  targetHandle: PIPELINE_CANVAS_NODE_SINK_HANDLE_ID,
});

export const usePipelineCanvasRoutes = ({ search, sinkIds }: PipelineCanvasRoutesOptions) => {
  const { edges } = usePipelineCanvasState();
  const connectionByNodeId = usePipelineCanvasConnections();
  const { issues, invalidEdgeIds, edgeValidationByEdgeId } = usePipelineCanvasValidation();
  const { groups: schemaGroups } = usePipelineCanvasSchemaChanges();
  const isContinuous = usePipelineExecutionMode() === ExecutionMode.CONTINUOUS;

  const routes = useMemo<PipelineCanvasRoute[]>(() => {
    const issuesByEdgeId = new Map<CanvasEdge["id"], string[]>();
    for (const issue of issues) {
      if (issue.edgeId === undefined || issue.kind !== PipelineCanvasValidationIssueKind.TRANSFORM)
        continue;
      issuesByEdgeId.set(issue.edgeId, [
        ...(issuesByEdgeId.get(issue.edgeId) ?? []),
        issue.message,
      ]);
    }

    const schemaChangesByKey = new Map(schemaGroups.map((group) => [group.id, group.changes]));
    const getSchemaStatus = (changes: PipelineSchemaChange[]) =>
      changes.length ? formatPipelineSchemaTableStatus(changes) : undefined;
    const edgeKeys = new Set(edges.map(getCanvasEdgeKey));
    const discoveredEdges = schemaGroups
      .filter((group) => isPipelineSchemaTableAdded(group.changes) && !edgeKeys.has(group.id))
      .map(createDiscoveredEdge);
    const discoveredIds = new Set(discoveredEdges.map((edge) => edge.id));

    const drafts = [...edges, ...discoveredEdges]
      .filter((edge) => sinkIds.length === 0 || sinkIds.includes(edge.target))
      .map<PipelineCanvasRouteDraft>((edge) => {
        const resource = getCanvasEdgeResource(edge);
        const sourceConnection = connectionByNodeId.get(edge.source);
        const schemaChanges = schemaChangesByKey.get(getCanvasEdgeKey(edge)) ?? [];
        return {
          edge,
          resource,
          sourceConnection,
          sinkConnection: connectionByNodeId.get(edge.target),
          groupKey: getPipelineCanvasRouteGroupKey(edge.source, resource),
          hasReadLevers: sourceConnection?.replication !== ReplicationMode.CDC && !isContinuous,
          transformStepCount: getTransformStepCount(edge.data?.transform, resource),
          issues: issuesByEdgeId.get(edge.id) ?? [],
          isInvalid: invalidEdgeIds.has(edge.id),
          isDiscovered: discoveredIds.has(edge.id),
          schemaStatus: getSchemaStatus(schemaChanges),
          schemaChanges,
          verdict: edgeValidationByEdgeId.get(edge.id),
        };
      })
      .filter((draft) =>
        isSearchMatch(
          search,
          draft.sourceConnection?.name ?? "",
          draft.resource,
          draft.sinkConnection?.name ?? "",
        ),
      );

    const groups = new Map<PipelineCanvasRoute["groupKey"], PipelineCanvasRouteDraft[]>();
    for (const draft of drafts) {
      groups.set(draft.groupKey, [...(groups.get(draft.groupKey) ?? []), draft]);
    }

    return [...groups.values()]
      .map((group) => group.sort(compareSinks))
      .sort(compareGroups)
      .flatMap((group) => {
        const groupSchemaStatus = getSchemaStatus(group.flatMap((draft) => draft.schemaChanges));
        return group.map(({ schemaChanges: _schemaChanges, ...draft }, groupIndex) => ({
          ...draft,
          groupIndex,
          groupSize: group.length,
          groupSchemaStatus,
        }));
      });
  }, [
    edges,
    connectionByNodeId,
    issues,
    invalidEdgeIds,
    edgeValidationByEdgeId,
    schemaGroups,
    isContinuous,
    search,
    sinkIds,
  ]);

  return { routes, hasRoutes: edges.length > 0 };
};
