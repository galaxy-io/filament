import pluralize from "pluralize";

import type { PipelineGraph } from "@/gen/ingestion/v1/pipelines_pb";
import {
  type RunInfo,
  type RunResourceState,
  RunStatus,
  type SchemaRevision,
  type SchemaTransition,
} from "@/gen/ingestion/v1/runs_pb";

import {
  describePipelineSchemaTransition,
  formatPipelineSchemaChangeCount,
} from "@/pages/pipelines/components/schema/changes";
import {
  PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP,
  PIPELINE_SCHEMA_OPEN_STATES,
} from "@/pages/pipelines/components/schema/constants";
import {
  type PipelineSchemaChangeDescription,
  PipelineSchemaChangeKind,
} from "@/pages/pipelines/components/schema/types";
import {
  type PipelineHistorySchemaChange,
  type PipelineHistorySchemaChangesByRun,
  type PipelineHistorySchemaDetail,
  PipelineHistorySchemaState,
  type PipelineHistorySchemaSummary,
} from "@/pages/pipelines/history/types";

import { groupBy } from "@/utils/collections";

const TABLE_KIND: SchemaTransition["kind"] = "table";
const TABLE_DEFINITION_KIND: SchemaTransition["kind"] = "schema";

const APPLIED_STATE: SchemaTransition["state"] = "applied";
const DECLINED_STATE: SchemaTransition["state"] = "rejected";

const getRunRoutes = (graph: PipelineGraph | undefined, run: RunInfo): Set<string> => {
  const getNodeIds = (connectionId: string) =>
    (graph?.nodes ?? []).filter((node) => node.connectionId === connectionId).map(({ id }) => id);
  const sinkIds = getNodeIds(run.sinkConnectionId);
  return new Set(
    getNodeIds(run.sourceConnectionId).flatMap((sourceId) =>
      sinkIds.map((sinkId) => `route/${sourceId}/${sinkId}`),
    ),
  );
};

const isTransitionInRun = (
  { kind, resource, route }: SchemaTransition,
  run: RunInfo,
  routes: Set<string>,
): boolean =>
  routes.has(route) &&
  (kind === TABLE_KIND || run.resources.length === 0 || run.resources.includes(resource));

const isOpenDuringRun = (events: SchemaTransition[], run: RunInfo): boolean =>
  events.some((event, index) => {
    if (!PIPELINE_SCHEMA_OPEN_STATES.includes(event.state)) return false;
    const next = events[index + 1];
    const isOpened = event.runId === run.id || !run.endedAt || event.changedAt <= run.endedAt;
    const isClosed = !!next && (next.runId === run.id || next.changedAt <= run.startedAt);
    return isOpened && !isClosed;
  });

export const getPipelineHistorySchemaChanges = ({
  graph,
  runs,
  transitions,
  hasOlderRuns,
}: {
  graph: PipelineGraph | undefined;
  runs: RunInfo[];
  transitions: SchemaTransition[];
  hasOlderRuns: boolean;
}): PipelineHistorySchemaChangesByRun => {
  const startedRuns = runs
    .filter((run) => run.startedAt > 0n)
    .sort((left, right) => Number(left.startedAt - right.startedAt))
    .map((run) => ({ run, routes: getRunRoutes(graph, run) }));
  const oldestStartedAt = startedRuns[0]?.run.startedAt ?? 0n;
  const changesByRun = new Map<RunInfo["id"], PipelineHistorySchemaChange[]>();
  const addChange = (runId: RunInfo["id"], change: PipelineHistorySchemaChange) =>
    changesByRun.set(runId, [...(changesByRun.get(runId) ?? []), change]);

  for (const newestFirst of groupBy(transitions, ({ proposalId }) => proposalId).values()) {
    const events = [...newestFirst].reverse();
    const [first] = events;
    if (!first) continue;
    const proposalRuns = startedRuns.filter(({ run, routes }) =>
      isTransitionInRun(first, run, routes),
    );

    for (const transition of events) {
      if (transition.state === APPLIED_STATE && transition.runId) {
        addChange(transition.runId, { state: PipelineHistorySchemaState.APPLIED, transition });
      }
      if (transition.state !== DECLINED_STATE || transition.kind === TABLE_KIND) continue;
      if (hasOlderRuns && transition.changedAt < oldestStartedAt) continue;
      const effective = proposalRuns.find(({ run }) => run.startedAt >= transition.changedAt);
      if (effective) {
        addChange(effective.run.id, { state: PipelineHistorySchemaState.DECLINED, transition });
      }
    }

    for (const { run } of proposalRuns) {
      if (isOpenDuringRun(events, run)) {
        addChange(run.id, { state: PipelineHistorySchemaState.OPEN, transition: first });
      }
    }
  }
  return changesByRun;
};

const isOpen = ({ state }: PipelineHistorySchemaChange): boolean =>
  state === PipelineHistorySchemaState.OPEN;

const formatOpenLabel = (count: number): string =>
  `${formatPipelineSchemaChangeCount(count)} to review`;

export const getPipelineHistoryPausedResources = (
  changes: PipelineHistorySchemaChange[],
): RunResourceState["resourceName"][] => [
  ...new Set(
    changes
      .filter((change) => isOpen(change) && change.transition.kind !== TABLE_DEFINITION_KIND)
      .map(({ transition }) => transition.resource),
  ),
];

export const getPipelineHistoryPausedTables = (
  changes: PipelineHistorySchemaChange[],
): RunResourceState["resourceName"][] =>
  changes
    .filter((change) => isOpen(change) && change.transition.kind === TABLE_KIND)
    .map(({ transition }) => transition.resource);

export const summarizePipelineHistoryRunChanges = (
  changes: PipelineHistorySchemaChange[],
): Pick<PipelineHistorySchemaSummary, "label" | "isOpen"> | undefined => {
  if (changes.length === 0) return undefined;
  const settledCount = changes.filter((change) => !isOpen(change)).length;
  return settledCount > 0
    ? { label: `${formatPipelineSchemaChangeCount(settledCount)} applied`, isOpen: false }
    : { label: formatOpenLabel(changes.length), isOpen: true };
};

type PipelineHistorySettledState = Exclude<
  PipelineHistorySchemaState,
  PipelineHistorySchemaState.OPEN
>;

const SETTLED_STATE_TO_KIND_TO_PHRASE_MAP: Record<
  PipelineHistorySettledState,
  Partial<Record<PipelineSchemaChangeKind, { noun: string; verb: string }>>
> = {
  [PipelineHistorySchemaState.APPLIED]: {
    [PipelineSchemaChangeKind.COLUMN_ADDED]: { noun: "column", verb: "added" },
    [PipelineSchemaChangeKind.COLUMN_REMOVED]: { noun: "column", verb: "removed" },
    [PipelineSchemaChangeKind.TYPE_WIDENED]: { noun: "column", verb: "widened" },
  },
  [PipelineHistorySchemaState.DECLINED]: {
    [PipelineSchemaChangeKind.COLUMN_ADDED]: { noun: "column", verb: "excluded" },
    [PipelineSchemaChangeKind.COLUMN_REMOVED]: { noun: "column", verb: "kept" },
    [PipelineSchemaChangeKind.TYPE_WIDENED]: { noun: "type", verb: "kept" },
    [PipelineSchemaChangeKind.TYPE_CHANGED]: { noun: "type", verb: "kept" },
  },
};

const DEFAULT_SETTLED_PHRASE = { noun: "column", verb: "changed" };

interface DescribedChange {
  change: PipelineHistorySchemaChange;
  description: PipelineSchemaChangeDescription;
}

const getSettledPhrase = ({ change, description }: DescribedChange) =>
  (change.state !== PipelineHistorySchemaState.OPEN &&
    SETTLED_STATE_TO_KIND_TO_PHRASE_MAP[change.state][description.kind]) ||
  DEFAULT_SETTLED_PHRASE;

const formatSettledLabel = (described: DescribedChange[]): string => {
  if (described.some(({ change }) => change.transition.kind === TABLE_KIND)) return "Table added";
  return [...groupBy(described, (entry) => getSettledPhrase(entry))]
    .map(([{ noun, verb }, entries]) => `${pluralize(noun, entries.length, true)} ${verb}`)
    .join(", ");
};

const formatAppliedDetail = (
  { kind, detail }: PipelineSchemaChangeDescription,
  revision: SchemaRevision,
): string => {
  if (kind === PipelineSchemaChangeKind.TABLE_ADDED) {
    return pluralize("column", revision.source.length, true);
  }
  return kind === PipelineSchemaChangeKind.COLUMN_ADDED ? `Added as ${detail}` : detail;
};

const formatDeclinedDetail = ({
  kind,
  alternativeDetail,
}: PipelineSchemaChangeDescription): string => {
  if (kind === PipelineSchemaChangeKind.COLUMN_ADDED) return "Not copied to the destination";
  if (kind === PipelineSchemaChangeKind.COLUMN_REMOVED) {
    return "Removed from the source, kept in the destination";
  }
  return `Kept as ${alternativeDetail}`;
};

const formatOpenDetail = (
  { kind, detail }: PipelineSchemaChangeDescription,
  isNamed: boolean,
): string => {
  if (kind === PipelineSchemaChangeKind.TABLE_ADDED) return "Found in the source";
  if (kind === PipelineSchemaChangeKind.COLUMN_REMOVED) return "Removed from the source";
  if (kind === PipelineSchemaChangeKind.TYPE_WIDENED || isNamed) return detail;
  return `${PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP[kind]}, ${detail}`;
};

const getChangeName = ({ change, description }: DescribedChange): string =>
  description.column || change.transition.resource;

const createDetails = (
  described: DescribedChange[],
  formatDetail: (entry: DescribedChange) => string,
): PipelineHistorySchemaDetail[] =>
  described.map((entry) => ({
    id: entry.change.transition.proposalId,
    name: getChangeName(entry),
    detail: formatDetail(entry),
  }));

export const summarizePipelineHistoryResourceChanges = (
  changes: PipelineHistorySchemaChange[],
  revision: SchemaRevision | undefined,
): PipelineHistorySchemaSummary | undefined => {
  if (!revision || changes.length === 0) return undefined;
  const described = changes.map((change) => ({
    change,
    description: describePipelineSchemaTransition(revision, change.transition),
  }));
  const open = described.filter(({ change }) => isOpen(change));
  const [firstOpen] = open;

  if (!firstOpen) {
    return {
      label: formatSettledLabel(described),
      isOpen: false,
      details: createDetails(described, ({ change, description }) =>
        change.state === PipelineHistorySchemaState.APPLIED
          ? formatAppliedDetail(description, revision)
          : formatDeclinedDetail(description),
      ),
    };
  }

  const { kind, canApply } = firstOpen.description;
  if (kind === PipelineSchemaChangeKind.OTHER) {
    return { label: PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP[kind], isOpen: true, details: [] };
  }
  const isNamed = open.length === 1 && !canApply;
  const namedLabel = isNamed ? PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP[kind] : undefined;
  return {
    label:
      kind === PipelineSchemaChangeKind.TABLE_ADDED
        ? "New table to review"
        : (namedLabel ?? formatOpenLabel(open.length)),
    isOpen: true,
    details: createDetails(open, ({ description }) => formatOpenDetail(description, isNamed)),
  };
};

export const getPipelineHistoryResourceStatus = (
  resource: RunResourceState,
  pausedResources: RunResourceState["resourceName"][],
): Pick<RunResourceState, "status" | "error"> =>
  pausedResources.includes(resource.resourceName) && resource.status !== RunStatus.COMPLETED
    ? { status: RunStatus.AWAITING_REVIEW, error: "" }
    : resource;
