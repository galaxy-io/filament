import { useMemo } from "react";

import type { SchemaRevision } from "@/gen/ingestion/v1/runs_pb";

import { getCanvasEdgeResource } from "@/pages/pipelines/canvas/graph/serialize";
import { usePipelineCanvasState } from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";

import { usePipelineParams } from "@/module/hooks";

import { useSchemaReviewsQuery } from "@/api/queries/runs";

export interface ReviewRow {
  edge: CanvasEdge;
  resource: string;
  revision?: SchemaRevision;
  discovered: boolean;
  ignored: boolean;
  pending: boolean;
  state?: string;
}

const matches = (edge: CanvasEdge, name: string) => {
  const [prefix, suffix] = edge.data?.includePattern?.split("*") ?? [];
  return (
    suffix !== undefined &&
    name.length >= prefix.length + suffix.length &&
    name.startsWith(prefix) &&
    name.endsWith(suffix)
  );
};

export const isBlocked = (row: ReviewRow) =>
  row.state === "blocked" || row.revision?.outcome === "blocked";

const isRetained = (edge: CanvasEdge, revision: SchemaRevision, name: string) =>
  edge.data?.retainColumns?.includes(name) &&
  revision.destinationBefore.some(
    (field) => field.name === name && field.nullable && !field.primaryKey,
  );

export const isProposalResolved = (
  edge: CanvasEdge,
  revision: SchemaRevision,
  p: SchemaRevision["proposals"][number],
) => {
  const data = edge.data;
  if (p.kind === "drop_field") return isRetained(edge, revision, p.column);
  if (
    p.kind === "add_field" &&
    data?.columns?.some((c) => c.resource === revision.resource && !c.columns.includes(p.column))
  )
    return true;
  if (!p.allowed) return false;
  return (
    (p.kind === "type" && data?.keepLimits?.includes(p.column)) ||
    data?.rejectedChanges?.[p.column] === p.token ||
    data?.approvedChanges?.[p.column] === p.token
  );
};

export const isResolved = (edge: CanvasEdge, revision: SchemaRevision) =>
  revision.proposals.length
    ? revision.proposals.every((p) => isProposalResolved(edge, revision, p))
    : revision.outcome === "prepared" || revision.outcome === "checked";

export const useSchemaReviews = (pendingOnly = true, watching = false) => {
  const { id } = usePipelineParams();
  const { edges } = usePipelineCanvasState();
  const { data, isLoading, isError, isFetching, isFetchedAfterMount } = useSchemaReviewsQuery(
    id,
    pendingOnly,
    watching,
  );
  const rows = useMemo(() => {
    const result: ReviewRow[] = [];
    const named = new Map<string, ReviewRow>();
    const key = (from: string, to: string, resource: string) =>
      JSON.stringify([from, to, resource]);
    for (const edge of edges) {
      const resource = getCanvasEdgeResource(edge);
      if (!resource) continue;
      const row: ReviewRow = { edge, resource, discovered: false, ignored: false, pending: false };
      result.push(row);
      named.set(key(edge.source, edge.target, resource), row);
    }
    for (const { fromNode, toNode, revision, proposals } of data?.reviews ?? []) {
      if (!revision) continue;
      const resource = revision.resource;
      const row = named.get(key(fromNode, toNode, resource));
      if (row) {
        if (
          (revision.policy !== "review" || proposals.some((p) => p.state === "approved")) &&
          (row.edge.data?.destinationResource || resource) === revision.destination
        ) {
          row.revision = revision;
          row.state = ["blocked", "pending", "rejected", "approved", "applied", "superseded"].find(
            (state) => proposals.some((p) => p.state === state),
          );
          if (
            row.state === "rejected" &&
            proposals
              .filter((p) => p.state === "rejected")
              .every((p) => {
                const config = row.edge.data;
                return (
                  config?.rejectedChanges?.[p.column] !== p.token &&
                  ((p.kind === "type" && config?.keepLimits?.includes(p.column)) ||
                    (p.kind === "drop_field" && isRetained(row.edge, revision, p.column)) ||
                    (p.kind === "add_field" &&
                      config?.columns?.some(
                        (selection) =>
                          selection.resource === resource && !selection.columns.includes(p.column),
                      )))
                );
              })
          )
            row.state = "reviewed";
          row.pending =
            (row.state === "pending" ||
              row.state === "blocked" ||
              (!row.state && revision.outcome !== "prepared" && revision.outcome !== "checked")) &&
            !isResolved(row.edge, revision);
        }
        continue;
      }
      const edge = edges.find(
        (item) => item.source === fromNode && item.target === toNode && matches(item, resource),
      );
      if (!edge) continue;
      const ignored = !!edge.data?.ignoredTables?.includes(resource);
      const pending =
        !ignored &&
        (edge.data?.reviewMatches ||
          revision.outcome === "blocked" ||
          (revision.policy !== "review" && revision.outcome === "pending approval"));
      result.push({ edge, resource, revision, discovered: true, ignored, pending });
    }
    return result;
  }, [data, edges]);
  const pending = rows.filter((row) => row.pending);
  return {
    rows,
    pending,
    isLoading: isLoading || (isFetching && !isFetchedAfterMount && pendingOnly && !pending.length),
    isError,
  };
};
