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
import type {
  SchemaColumn,
  SchemaReview,
  SchemaRevision,
  SchemaTransition,
} from "@/gen/ingestion/v1/runs_pb";

import {
  PIPELINE_SCHEMA_CHANGE_KIND_TO_ALTERNATIVE_MAP,
  PIPELINE_SCHEMA_OPEN_STATES,
  PIPELINE_SCHEMA_PREPARED_OUTCOME,
} from "@/pages/pipelines/components/schema/constants";
import {
  type PipelineSchemaChange,
  type PipelineSchemaChangeDescription,
  type PipelineSchemaChangeGroup,
  PipelineSchemaChangeKind,
  type PipelineSchemaColumns,
  type PipelineSchemaDecision,
} from "@/pages/pipelines/components/schema/types";

import { groupBy } from "@/utils/collections";

const COLUMN_TYPE_TO_SQL_TYPE_MAP: Partial<Record<SchemaColumn["type"], string>> = {
  int16: "smallint",
  int32: "integer",
  int64: "bigint",
  string: "text",
};

export const formatPipelineSchemaColumnType = ({
  type,
  precision,
  scale,
  length,
}: SchemaColumn): string => {
  if (precision) return `${type}(${precision},${scale})`;
  if (length) return `varchar(${length})`;
  return COLUMN_TYPE_TO_SQL_TYPE_MAP[type] ?? type;
};

const formatColumnTypes = (columns: SchemaColumn[]): string =>
  columns.map(formatPipelineSchemaColumnType).join(", ");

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
  if (
    kind === PipelineSchemaChangeKind.COLUMN_ADDED ||
    kind === PipelineSchemaChangeKind.TABLE_ADDED
  )
    return "Excluded";
  if (type === "decimal") return "Keep type, round values";
  if (type === "string") return "Keep type, shorten values";
  return "Keep type";
};

export const describePipelineSchemaTransition = (
  { landed, destinationBefore, proposals }: SchemaRevision,
  transition: SchemaTransition,
): PipelineSchemaChangeDescription => {
  const { column, token } = transition;
  const before = destinationBefore.find((candidate) => candidate.name === column);
  const after = landed.find((candidate) => candidate.name === column);
  const isAllowed = proposals.some((proposal) => proposal.allowed && proposal.token === token);
  const kind = getChangeKind(transition, isAllowed, !!before?.primaryKey || !!after?.primaryKey);
  const isKey = transition.kind === "key";
  const beforeKey = destinationBefore.filter((candidate) => candidate.primaryKey);
  const afterKey = landed.filter((candidate) => candidate.primaryKey);
  const beforeType = before ? formatPipelineSchemaColumnType(before) : "";
  const afterType = after ? formatPipelineSchemaColumnType(after) : "";

  return {
    kind,
    column: isKey ? afterKey.map((candidate) => candidate.name).join(", ") : column,
    detail: isKey
      ? formatTypeChange(formatColumnTypes(beforeKey), formatColumnTypes(afterKey))
      : formatTypeChange(beforeType, afterType),
    alternativeDetail: beforeType || afterType,
    alternativeLabel: getAlternativeLabel(kind, before?.type),
    canApply:
      kind === PipelineSchemaChangeKind.TABLE_ADDED ||
      (kind === PipelineSchemaChangeKind.COLUMN_REMOVED
        ? !!before?.nullable && !before.primaryKey
        : isAllowed),
  };
};

const getReviewChanges = ({
  fromNode,
  toNode,
  revision,
  proposals,
}: SchemaReview): PipelineSchemaChange[] => {
  if (!revision) return [];
  const { resource, source } = revision;

  return proposals
    .filter((proposal) => PIPELINE_SCHEMA_OPEN_STATES.includes(proposal.state))
    .map((proposal) => ({
      ...describePipelineSchemaTransition(revision, proposal),
      id: [fromNode, toNode, resource, proposal.kind, proposal.column, proposal.token].join("|"),
      fromNode,
      toNode,
      resource,
      token: proposal.token,
      sourceColumns: source.map((candidate) => candidate.name),
    }));
};

export const getPipelineSchemaChanges = (reviews: SchemaReview[]): PipelineSchemaChange[] =>
  reviews.flatMap(getReviewChanges);

export const getPipelineSchemaColumns = ({
  revision,
  proposals,
}: SchemaReview): PipelineSchemaColumns | undefined => {
  if (!revision?.inspected) return undefined;
  const { source, landed, destinationBefore, outcome } = revision;
  const landedNames = new Set(landed.map((column) => column.name));
  const removed = destinationBefore.filter((column) => !landedNames.has(column.name));
  return {
    source,
    destination:
      outcome === PIPELINE_SCHEMA_PREPARED_OUTCOME ? [...removed, ...landed] : destinationBefore,
    removed,
    changed: proposals
      .filter((proposal) => PIPELINE_SCHEMA_OPEN_STATES.includes(proposal.state))
      .map((proposal) => proposal.column),
  };
};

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

export const isPipelineSchemaTableAdded = (changes: PipelineSchemaChange[]): boolean =>
  changes.some((change) => change.kind === PipelineSchemaChangeKind.TABLE_ADDED);

export const formatPipelineSchemaTableStatus = (changes: PipelineSchemaChange[]): string =>
  isPipelineSchemaTableAdded(changes)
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
