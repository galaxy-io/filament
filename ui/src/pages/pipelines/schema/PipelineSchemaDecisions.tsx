import { type FC, useMemo } from "react";

import {
  ClockCounterClockwiseIcon,
  MagnifyingGlassIcon,
  PencilSimpleIcon,
  PlayIcon,
} from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import SearchInput from "@galaxy-io/dls/inputs/SearchInput";
import ToggleInput, {
  ToggleInputSize,
  ToggleInputVariant,
} from "@galaxy-io/dls/inputs/ToggleInput";
import Divider from "@galaxy-io/dls/layout/Divider";
import EmptyLayout from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems, FlexDirection, FlexWrap } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import PendingLayout from "@galaxy-io/dls/layout/PendingLayout";
import ScrollArea from "@galaxy-io/dls/layout/ScrollArea";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { isSearchMatch } from "@galaxy-io/dls/utils/search";

import type { PipelineVersion } from "@/gen/ingestion/v1/pipelines_pb";
import type { SchemaTransition } from "@/gen/ingestion/v1/runs_pb";

import { getProtoEdgeKey } from "@/pages/pipelines/canvas/graph/serialize";
import PipelineSchemaHistory from "@/pages/pipelines/schema/PipelineSchemaHistory";
import PipelineSchemaIcon from "@/pages/pipelines/schema/PipelineSchemaIcon";

import {
  useFilamentSearchUpdate,
  usePipelineParams,
  usePipelineSchemaSearch,
} from "@/module/hooks";
import type { PipelineSchemaSearch } from "@/module/schemas";

import { createGetPipelineInput, useSuspenseGetPipelineQuery } from "@/api/queries/pipelines";
import { useSchemaTransitionsQuery } from "@/api/queries/runs";

import { LIST_SEARCH_DEBOUNCE_MS } from "@/constants";

import { formatTimestamp, formatVersion } from "@/utils/format";

interface Decision {
  route: string;
  transition?: SchemaTransition;
  approval?: string;
  version: Pick<PipelineVersion, "createdAt" | "createdByUserId" | "version">;
  table: string;
  column: string;
  action: string;
}

const decisions = (versions: PipelineVersion[]) => {
  const result: Decision[] = [];
  const sorted = [...versions].sort((a, b) => Number(b.version - a.version));
  sorted.forEach((version, index) => {
    const prior = sorted[index + 1];
    if (!prior || prior.version + 1n !== version.version) return;
    const previous = new Map(prior.graph?.edges.map((edge) => [getProtoEdgeKey(edge), edge]));
    for (const edge of version.graph?.edges ?? []) {
      const key = getProtoEdgeKey(edge);
      const old = previous.get(key);
      const record = (action: string, column = "", table = edge.resource) => {
        result.push({
          route: key,
          approval: action === "Approved change" ? edge.approvedChanges[column] : undefined,
          version,
          table,
          column,
          action,
        });
      };
      if (!old) {
        if (edge.resource) record("Added table");
        continue;
      }
      previous.delete(key);
      if (edge.reviewSchema !== old.reviewSchema)
        record(edge.reviewSchema ? "Required review" : "Restored sink policy");
      for (const [name, token] of Object.entries(edge.approvedChanges))
        if (old.approvedChanges[name] !== token) record("Approved change", name);
      for (const name of Object.keys(old.approvedChanges))
        if (!edge.approvedChanges[name]) record("Removed approval", name);
      for (const [name, token] of Object.entries(edge.rejectedChanges))
        if (old.rejectedChanges[name] !== token) record("Rejected change", name);
      for (const name of Object.keys(old.rejectedChanges))
        if (!edge.rejectedChanges[name]) record("Removed rejection", name);
      for (const [name, size] of Object.entries(edge.columnTypes))
        if (old.columnTypes[name] !== size) record(`Set ${size}`, name);
      for (const name of Object.keys(old.columnTypes))
        if (!edge.columnTypes[name]) record("Removed custom size", name);
      for (const table of edge.ignoredTables)
        if (!old.ignoredTables.includes(table)) record("Ignored table", "", table);
      for (const table of old.ignoredTables)
        if (!edge.ignoredTables.includes(table)) record("Restored table", "", table);
      for (const name of edge.keepLimits)
        if (!old.keepLimits.includes(name)) record("Kept destination limit", name);
      for (const name of old.keepLimits)
        if (!edge.keepLimits.includes(name)) record("Released destination limit", name);
      for (const name of edge.retainColumns)
        if (!old.retainColumns.includes(name)) record("Retained column", name);
      for (const name of old.retainColumns)
        if (!edge.retainColumns.includes(name)) record("Released column", name);
      if (JSON.stringify(edge.columns) !== JSON.stringify(old.columns))
        record("Changed column selection");
    }
    for (const edge of previous.values())
      if (edge.resource)
        result.push({
          route: getProtoEdgeKey(edge),
          version,
          table: edge.resource,
          column: "",
          action: "Removed table",
        });
  });
  return result;
};

const actions: Record<string, string> = {
  type: "Type change",
  table: "New table",
  add_field: "New column",
  drop_field: "Column removal",
  nullability: "Nullability change",
  key: "Primary key change",
  order: "Column order change",
  engine: "Engine change",
  destination: "Destination change",
  semantics: "Semantics change",
  schema: "Schema change",
};

const transitionRow = (p: SchemaTransition): Decision => ({
  transition: p,
  route: p.route,
  version: { createdAt: p.changedAt, version: p.version, createdByUserId: p.actor },
  table: p.resource,
  column: p.column,
  action: actions[p.kind] ?? p.kind.replace(/_/g, " "),
});

interface HistoryGroup {
  row: Decision;
  changes: Map<string, string[]>;
}

const originLabel = (event?: SchemaTransition) =>
  event?.runId ? "Run" : event?.checkId ? "Schema check" : "Pipeline edit";

const groupHistory = (rows: Decision[], search: string) => {
  const groups = new Map<string, HistoryGroup>();
  for (const row of rows) {
    const { transition: event, version, table, route, column, action } = row;
    if (
      !isSearchMatch(
        search,
        [
          table,
          column,
          action,
          event?.state ?? "Saved",
          originLabel(event),
          version.createdByUserId,
          formatVersion(version.version),
        ].join(" "),
      )
    )
      continue;
    const key = JSON.stringify([
      route,
      table,
      String(version.version),
      event?.state,
      event?.runId,
      event?.runId ? String(version.createdAt) : undefined,
      event?.checkId,
      version.createdByUserId,
    ]);
    let group = groups.get(key);
    if (!group) {
      group = { row, changes: new Map() };
      groups.set(key, group);
    }
    const columns = group.changes.get(action) ?? [];
    if (column) columns.push(column);
    group.changes.set(action, columns);
  }
  return Array.from(groups);
};

const HistoryEntry: FC<HistoryGroup> = ({ row, changes }) => {
  const { transition: event, version } = row;
  const state =
    event?.kind === "table" && event.state === "rejected" ? "ignored" : (event?.state ?? "saved");
  const origin = [
    originLabel(event),
    version.createdByUserId,
    version.version ? formatVersion(version.version) : "",
  ]
    .filter(Boolean)
    .join(" · ");
  return (
    <Flex direction={FlexDirection.COLUMN} fillWidth>
      <Flex direction={FlexDirection.COLUMN} padding={[16, 16]} gap={8} fillWidth>
        <Flex gap={8} alignItems={AlignItems.CENTER} fillWidth>
          <PipelineSchemaIcon
            kind={state === "pending" && event?.kind === "table" ? "table" : state}
          />
          <Text family={FontFamily.MONO} weight={TextWeight.MEDIUM} lineClamp={1}>
            {row.table || "All tables"}
          </Text>
          <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
            {state === "pending" ? "Review opened" : state.charAt(0).toUpperCase() + state.slice(1)}
          </Text>
          <FlexItem grow={1} />
          <FlexItem shrink={0}>
            <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
              {formatTimestamp(version.createdAt)}
            </Text>
          </FlexItem>
        </Flex>
        <Flex direction={FlexDirection.COLUMN} gap={4} padding={[0, 16]}>
          {Array.from(changes, ([action, columns]) => (
            <Flex key={action} gap={8} alignItems={AlignItems.BASELINE} wrap={FlexWrap.WRAP}>
              <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                {action}
              </Text>
              {columns.length > 0 && (
                <Text family={FontFamily.MONO} size={TextSize.BODY_SM} isSelectable>
                  {columns.join(", ")}
                </Text>
              )}
            </Flex>
          ))}
          <Flex alignItems={AlignItems.CENTER} gap={4}>
            <Icon
              component={
                event?.runId ? PlayIcon : event?.checkId ? MagnifyingGlassIcon : PencilSimpleIcon
              }
              size={12}
              variant={IconVariant.TERTIARY}
              tooltip={event?.runId || event?.checkId || undefined}
            />
            <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY} isSelectable>
              {origin}
            </Text>
          </Flex>
        </Flex>
      </Flex>
      <Divider />
    </Flex>
  );
};

type HistoryView = "all" | "proposals" | "settings" | "runs";
const PipelineSchemaDecisions: FC = () => {
  const { id } = usePipelineParams();
  const { data } = useSuspenseGetPipelineQuery({ input: createGetPipelineInput(id) });
  const { schemaHistory: view = "all", schemaSearch: search = "" } = usePipelineSchemaSearch();
  const updateSearch = useFilamentSearchUpdate<PipelineSchemaSearch>();
  const history = useSchemaTransitionsQuery(id);
  const rows = useMemo(() => {
    if (view === "runs") return [];
    const events = (history.data?.transitions ?? []).map(transitionRow);
    if (view === "proposals") return events;
    const config = decisions(data.pipeline?.versions ?? []);
    if (view === "settings") return config;
    const approvals = new Set(
      events.flatMap(({ transition }) =>
        transition?.state === "approved" ? [`${transition.version}:${transition.token}`] : [],
      ),
    );
    return [
      ...events,
      ...config.filter((c) => !c.approval || !approvals.has(`${c.version.version}:${c.approval}`)),
    ].sort((a, b) => Number(b.version.createdAt - a.version.createdAt));
  }, [view, history.data, data.pipeline?.versions]);
  const groups = useMemo(() => groupHistory(rows, search), [rows, search]);
  return (
    <Flex direction={FlexDirection.COLUMN} grow={1} basis={0} minHeight={0} fillWidth>
      <Flex
        padding={[12, 16]}
        gap={12}
        alignItems={AlignItems.CENTER}
        wrap={FlexWrap.WRAP}
        fillWidth
      >
        <ToggleInput<HistoryView>
          ariaLabel="Schema history filter"
          size={ToggleInputSize.SMALL}
          variant={ToggleInputVariant.PRIMARY}
          options={[
            { id: "all", label: "All changes" },
            { id: "proposals", label: "Proposals" },
            { id: "settings", label: "Configuration" },
            { id: "runs", label: "Run details" },
          ]}
          value={view}
          onChange={(next) => {
            void updateSearch((prev) => ({
              ...prev,
              schemaHistory: next === "all" ? undefined : next,
              schemaSearch: next === "runs" || view === "runs" ? undefined : prev.schemaSearch,
            }));
          }}
        />
        {view !== "runs" && (
          <>
            <FlexItem grow={1} />
            <FlexItem basis={240}>
              <SearchInput
                ariaLabel="Search schema history"
                placeholder="Search history..."
                variant={InputVariant.SECONDARY}
                debounceMs={LIST_SEARCH_DEBOUNCE_MS}
                defaultValue={search}
                onSearch={(term) =>
                  void updateSearch((prev) => ({ ...prev, schemaSearch: term || undefined }), {
                    replace: true,
                  })
                }
                fillWidth
              />
            </FlexItem>
          </>
        )}
      </Flex>
      <Divider />
      {view === "runs" ? (
        <PipelineSchemaHistory />
      ) : view !== "settings" && history.isLoading ? (
        <PendingLayout />
      ) : (
        <>
          {view !== "settings" && history.isError && (
            <Flex padding={[12, 16]}>
              <Text variant={TextVariant.ERROR}>Could not load proposals</Text>
            </Flex>
          )}
          {groups.length ? (
            <FlexItem grow={1} minHeight={0}>
              <ScrollArea key={view + search}>
                {groups.map(([key, group]) => (
                  <HistoryEntry key={key} {...group} />
                ))}
              </ScrollArea>
            </FlexItem>
          ) : (
            <EmptyLayout
              icon={ClockCounterClockwiseIcon}
              header={search ? "No matching changes" : "No changes yet"}
              description={
                search
                  ? "Try a different table or column."
                  : view === "settings"
                    ? "Configuration changes appear when you save the pipeline."
                    : "Changes appear after a schema check or run."
              }
            />
          )}
        </>
      )}
    </Flex>
  );
};
export default PipelineSchemaDecisions;
