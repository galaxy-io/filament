import { clone, create } from "@bufbuild/protobuf";
import pluralize from "pluralize";

import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";

import { ReadMode } from "@/gen/ingestion/v1/common_pb";
import {
  type PipelineEdge,
  PipelineEdgeSchema,
  type PipelineGraph,
  PipelineGraphSchema,
  ResourceColumnSelectionSchema,
} from "@/gen/ingestion/v1/pipelines_pb";
import type { SchemaColumn, SchemaReview, SchemaTransition } from "@/gen/ingestion/v1/runs_pb";

import { PIPELINE_SCHEMA_CHANGE_KIND_TO_ALTERNATIVE_MAP } from "@/pages/pipelines/components/schema/constants";
import {
  type PipelineSchemaChange,
  type PipelineSchemaChangeGroup,
  PipelineSchemaChangeKind,
  type PipelineSchemaDecision,
} from "@/pages/pipelines/components/schema/types";

import { groupBy } from "@/utils/collections";

const OPEN_STATES = ["pending", "blocked"];

const COLUMN_TYPE_TO_SQL_TYPE_MAP: Partial<Record<SchemaColumn["type"], string>> = {
  int16: "smallint",
  int32: "integer",
  int64: "bigint",
  string: "text",
};

const formatColumnType = ({ type, precision, scale, length }: SchemaColumn): string => {
  if (precision) return `${type}(${precision},${scale})`;
  if (length) return `varchar(${length})`;
  return COLUMN_TYPE_TO_SQL_TYPE_MAP[type] ?? type;
};

const formatColumnTypes = (columns: SchemaColumn[]): string =>
  columns.map(formatColumnType).join(", ");

const formatTypeChange = (before: string, after: string): string =>
  before && after && before !== after ? `${before} → ${after}` : after || before || EMPTY_VALUE;

const PROPOSAL_KIND_TO_CHANGE_KIND_MAP: Partial<
  Record<SchemaTransition["kind"], PipelineSchemaChangeKind>
> = {
  table: PipelineSchemaChangeKind.TABLE_ADDED,
  add_field: PipelineSchemaChangeKind.COLUMN_ADDED,
  drop_field: PipelineSchemaChangeKind.COLUMN_REMOVED,
  type: PipelineSchemaChangeKind.TYPE_WIDENED,
  key: PipelineSchemaChangeKind.KEY_CHANGED,
};

const getChangeKind = (
  proposal: SchemaTransition,
  isAllowed: boolean,
  isKeyColumn: boolean,
): PipelineSchemaChangeKind => {
  const kind = PROPOSAL_KIND_TO_CHANGE_KIND_MAP[proposal.kind] ?? PipelineSchemaChangeKind.OTHER;
  if (kind !== PipelineSchemaChangeKind.TYPE_WIDENED) return kind;
  if (isKeyColumn) return PipelineSchemaChangeKind.KEY_CHANGED;
  return isAllowed ? kind : PipelineSchemaChangeKind.TYPE_CHANGED;
};

const getAlternativeLabel = (
  kind: PipelineSchemaChangeKind,
  type: SchemaColumn["type"] | undefined,
): string => {
  if (kind === PipelineSchemaChangeKind.COLUMN_ADDED) return "Left out";
  if (kind === PipelineSchemaChangeKind.TABLE_ADDED) return "Ignored";
  if (type === "decimal") return "Keep type, round values";
  if (type === "string") return "Keep type, shorten values";
  return "Keep type";
};

const getReviewChanges = ({
  fromNode,
  toNode,
  revision,
  proposals,
}: SchemaReview): PipelineSchemaChange[] => {
  if (!revision) return [];
  const { resource, source, landed, destinationBefore } = revision;
  const allowedTokens = new Set(
    revision.proposals.filter((proposal) => proposal.allowed).map((proposal) => proposal.token),
  );

  return proposals
    .filter((proposal) => OPEN_STATES.includes(proposal.state))
    .map((proposal) => {
      const { column, token } = proposal;
      const before = destinationBefore.find((candidate) => candidate.name === column);
      const after = landed.find((candidate) => candidate.name === column);
      const isAllowed = allowedTokens.has(token);
      const kind = getChangeKind(proposal, isAllowed, !!before?.primaryKey || !!after?.primaryKey);
      const isKey = proposal.kind === "key";
      const beforeKey = destinationBefore.filter((candidate) => candidate.primaryKey);
      const afterKey = landed.filter((candidate) => candidate.primaryKey);
      const beforeType = before ? formatColumnType(before) : "";
      const afterType = after ? formatColumnType(after) : "";

      return {
        id: [fromNode, toNode, resource, proposal.kind, column, token].join("|"),
        kind,
        fromNode,
        toNode,
        resource,
        column: isKey ? afterKey.map((candidate) => candidate.name).join(", ") : column,
        token,
        detail: isKey
          ? formatTypeChange(formatColumnTypes(beforeKey), formatColumnTypes(afterKey))
          : formatTypeChange(beforeType, afterType),
        alternativeDetail: beforeType || afterType,
        alternativeLabel: getAlternativeLabel(kind, before?.type),
        sourceColumns: source.map((candidate) => candidate.name),
        canApply:
          kind === PipelineSchemaChangeKind.TABLE_ADDED ||
          (kind === PipelineSchemaChangeKind.COLUMN_REMOVED
            ? !!before?.nullable && !before.primaryKey
            : isAllowed),
      };
    });
};

export const getPipelineSchemaChanges = (reviews: SchemaReview[]): PipelineSchemaChange[] =>
  reviews.flatMap(getReviewChanges);

const isGroupStuck = ({ changes }: PipelineSchemaChangeGroup): boolean =>
  changes.every((change) => !change.canApply);

export const groupPipelineSchemaChanges = (
  changes: PipelineSchemaChange[],
): PipelineSchemaChangeGroup[] =>
  [...groupBy(changes, (change) => [change.fromNode, change.resource, change.toNode].join("|"))]
    .flatMap(([id, [first, ...rest]]) =>
      first
        ? [
            {
              id,
              fromNode: first.fromNode,
              toNode: first.toNode,
              resource: first.resource,
              changes: [first, ...rest],
            },
          ]
        : [],
    )
    .sort((left, right) => Number(isGroupStuck(left)) - Number(isGroupStuck(right)));

export const canApprovePipelineSchemaChange = (
  { kind, canApply }: PipelineSchemaChange,
  isAlternative: boolean,
): boolean => (isAlternative ? !!PIPELINE_SCHEMA_CHANGE_KIND_TO_ALTERNATIVE_MAP[kind] : canApply);

export const formatPipelineSchemaChangeCount = (count: number): string =>
  pluralize("change", count, true);

export const formatPipelineSchemaReviewLabel = (count: number): string =>
  `Review ${pluralize("schema change", count, true)}`;

export const formatPipelineSchemaTableStatus = (changes: PipelineSchemaChange[]): string =>
  changes.some((change) => change.kind === PipelineSchemaChangeKind.TABLE_ADDED)
    ? "New table"
    : formatPipelineSchemaChangeCount(changes.length);

const leaveOutColumn = (
  edge: PipelineEdge,
  { resource, column, sourceColumns }: PipelineSchemaChange,
) => {
  const selection = edge.columns.find((candidate) => candidate.resource === resource);
  const columns = (selection?.columns ?? sourceColumns).filter((name) => name !== column);
  edge.columns = [
    ...edge.columns.filter((candidate) => candidate.resource !== resource),
    create(ResourceColumnSelectionSchema, { resource, columns }),
  ];
};

const createDiscoveredEdge = (
  pattern: PipelineEdge,
  resource: PipelineEdge["resource"],
): PipelineEdge =>
  create(PipelineEdgeSchema, {
    fromNode: pattern.fromNode,
    toNode: pattern.toNode,
    resource,
    readMode: pattern.readMode === ReadMode.INCREMENTAL ? ReadMode.FULL : pattern.readMode,
    writeMode: pattern.writeMode,
    reviewSchema: pattern.reviewSchema,
    hourlySchemaCheck: pattern.hourlySchemaCheck,
  });

export const applyPipelineSchemaDecisions = (
  graph: PipelineGraph,
  decisions: PipelineSchemaDecision[],
): PipelineGraph => {
  const next = clone(PipelineGraphSchema, graph);

  for (const { change, isAlternative } of decisions) {
    const { kind, fromNode, toNode, resource, column, token } = change;
    const routeEdges = next.edges.filter(
      (edge) => edge.fromNode === fromNode && edge.toNode === toNode,
    );

    if (kind === PipelineSchemaChangeKind.TABLE_ADDED) {
      const pattern = routeEdges.find((edge) => edge.includePattern);
      if (!pattern) continue;
      if (isAlternative) {
        pattern.ignoredTables = [...new Set([...pattern.ignoredTables, resource])];
      } else {
        next.edges.push(createDiscoveredEdge(pattern, resource));
      }
      continue;
    }

    const edge = routeEdges.find((candidate) => candidate.resource === resource);
    if (!edge) continue;
    if (kind === PipelineSchemaChangeKind.COLUMN_REMOVED) {
      edge.retainColumns = [...new Set([...edge.retainColumns, column])];
    } else if (!isAlternative) {
      edge.approvedChanges = { ...edge.approvedChanges, [column]: token };
      edge.keepLimits = edge.keepLimits.filter((name) => name !== column);
    } else if (kind === PipelineSchemaChangeKind.COLUMN_ADDED) {
      leaveOutColumn(edge, change);
    } else {
      edge.keepLimits = [...new Set([...edge.keepLimits, column])];
    }
  }
  return next;
};
