import { type FC, useMemo } from "react";

import { create } from "@bufbuild/protobuf";
import { ClockCounterClockwiseIcon } from "@phosphor-icons/react";

import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import SearchInput from "@galaxy-io/dls/inputs/SearchInput";
import SelectInput, { SelectInputVariant } from "@galaxy-io/dls/inputs/SelectInput";
import Divider from "@galaxy-io/dls/layout/Divider";
import EmptyLayout from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import InfiniteTable from "@galaxy-io/dls/table/InfiniteTable";
import type { TableColumn } from "@galaxy-io/dls/table/types";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { EMPTY_VALUE, formatNumber } from "@galaxy-io/dls/utils/format";
import { isSearchMatch } from "@galaxy-io/dls/utils/search";

import { GetRunRequestSchema, type RunInfo, type SchemaRevision } from "@/gen/ingestion/v1/runs_pb";

import { PIPELINE_RUN_EXECUTED_STATUSES } from "@/components/runs/constants";

import { getPipelineHistoryRunTimestamp } from "@/pages/pipelines/history/utils";
import PipelineSchemaDetails from "@/pages/pipelines/schema/PipelineSchemaDetails";
import PipelineSchemaIcon from "@/pages/pipelines/schema/PipelineSchemaIcon";

import {
  useFilamentSearchUpdate,
  usePipelineParams,
  usePipelineSchemaSearch,
} from "@/module/hooks";
import type { PipelineSchemaSearch } from "@/module/schemas";

import { useGetRunQuery, useSuspenseListRunsInfiniteQuery } from "@/api/queries/runs";

import { LIST_SEARCH_DEBOUNCE_MS } from "@/constants";

import { formatTimestamp } from "@/utils/format";

type Revision = SchemaRevision & { revision: number };

const columns: TableColumn<Revision>[] = [
  {
    id: "resource",
    header: "Resource",
    isRowHeader: true,
    cell: ({ row }) => (
      <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
        {row.resource}
      </Text>
    ),
  },
  {
    id: "outcome",
    header: "Preparation",
    width: 164,
    cell: ({ row }) => (
      <Flex alignItems={AlignItems.CENTER} gap={8}>
        <PipelineSchemaIcon kind={row.outcome} />
        <Text size={TextSize.BODY_SM}>
          {row.outcome === "pending approval"
            ? "Held for review"
            : row.outcome.charAt(0).toUpperCase() + row.outcome.slice(1)}
        </Text>
      </Flex>
    ),
  },
  {
    id: "reviewState",
    header: "Current decision",
    width: 166,
    cell: ({ row }) =>
      row.reviewState ? (
        <Flex alignItems={AlignItems.CENTER} gap={8}>
          <PipelineSchemaIcon kind={row.reviewState} />
          <Text size={TextSize.BODY_SM}>
            {row.reviewState === "pending"
              ? "Review needed"
              : row.reviewState.charAt(0).toUpperCase() + row.reviewState.slice(1)}
          </Text>
        </Flex>
      ) : (
        <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
          {EMPTY_VALUE}
        </Text>
      ),
  },
  {
    id: "policy",
    header: "Policy",
    width: 144,
    cell: ({ row }) => (
      <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
        {row.policy
          ? row.policy.charAt(0).toUpperCase() + row.policy.slice(1).replace(/_/g, " ")
          : "Connector default"}
      </Text>
    ),
  },
  ...(["revision", "columns", "changes"] as const).map((id) => ({
    id,
    header: { revision: "Revision", columns: "Columns", changes: "Changes" }[id],
    width: 92,
    align: "right" as const,
    cell: ({ row }: { row: Revision }) => (
      <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
        {row.policy === "review"
          ? EMPTY_VALUE
          : formatNumber(
              { revision: row.revision, columns: row.landed.length, changes: row.changes.length }[
                id
              ],
            )}
      </Text>
    ),
  })),
];

const runOption = (run: RunInfo) => ({
  id: run.id,
  label: formatTimestamp(getPipelineHistoryRunTimestamp(run).timestamp),
  icon: ClockCounterClockwiseIcon,
  description: run.id,
});

const PipelineSchemaHistory: FC = () => {
  const { id } = usePipelineParams();
  const { schemaRun: selected, schemaSearch: search = "" } = usePipelineSchemaSearch();
  const updateSearch = useFilamentSearchUpdate<PipelineSchemaSearch>();
  const runs = useSuspenseListRunsInfiniteQuery({
    input: { pipelineId: id, status: PIPELINE_RUN_EXECUTED_STATUSES },
  });
  const options = useMemo(
    () => runs.data.pages.flatMap((page) => page.runs.map(runOption)),
    [runs.data.pages],
  );
  const runId = selected ?? options[0]?.id;
  const {
    data,
    isLoading,
    isError: failed,
  } = useGetRunQuery({
    input: create(GetRunRequestSchema, { runId, includeSchemaHistory: true }),
    options: { enabled: !!runId, refetchOnMount: "always" },
  });
  const run = data?.snapshot?.run;
  const matches =
    run?.pipelineId === id &&
    run.id === runId &&
    PIPELINE_RUN_EXECUTED_STATUSES.some((status) => status === run.status);
  const isError = failed || (!!run && !matches);
  const history = matches ? data?.snapshot?.schemaHistory : undefined;
  const choices =
    matches && !options.some((option) => option.id === runId)
      ? [runOption(run), ...options]
      : options;
  const rows = useMemo(() => {
    const seen = new Map<string, number>();
    return (history ?? [])
      .map((item) => {
        const revision = (seen.get(item.resource) ?? 0) + 1;
        seen.set(item.resource, revision);
        return { ...item, revision };
      })
      .filter(
        (row) => isSearchMatch(search, row.resource) || isSearchMatch(search, row.destination),
      );
  }, [history, search]);

  if (!runId)
    return (
      <EmptyLayout header="No runs yet" description="Run the pipeline to see its schema history." />
    );
  return (
    <Flex direction={FlexDirection.COLUMN} grow={1} basis={0} minHeight={0} fillWidth>
      <Flex alignItems={AlignItems.CENTER} gap={12} padding={[12, 16]} fillWidth>
        <FlexItem basis={248}>
          <SelectInput
            ariaLabel="Run"
            options={choices}
            value={runId}
            onChange={(next) =>
              void updateSearch((prev) => ({ ...prev, schemaRun: next || undefined }))
            }
            onEndReached={() => {
              if (runs.hasNextPage && !runs.isFetchingNextPage) void runs.fetchNextPage();
            }}
            variant={SelectInputVariant.SECONDARY}
            fillWidth
          />
        </FlexItem>
        <FlexItem basis={260}>
          <SearchInput
            ariaLabel="Search resources"
            placeholder="Search resources..."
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
      </Flex>
      <Divider />
      <InfiniteTable<Revision>
        key={runId}
        ariaLabel="Schema history"
        columns={columns}
        data={rows}
        getRowId={(row) => JSON.stringify([row.resource, row.revision])}
        renderExpandedRow={(row) => <PipelineSchemaDetails revision={row} />}
        isLoading={isLoading}
        emptyState={
          isError ? (
            <EmptyLayout header="Could not load schema history" />
          ) : history?.length ? (
            <EmptyLayout header="No resources match your search" />
          ) : (
            <EmptyLayout
              header="No schemas recorded"
              description="This run has no schema preparation events."
            />
          )
        }
      />
    </Flex>
  );
};
export default PipelineSchemaHistory;
