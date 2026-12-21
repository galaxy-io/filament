import type { FC } from "react";

import { ArrowsClockwiseIcon, ClockCounterClockwiseIcon, TableIcon } from "@phosphor-icons/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Alert, { AlertVariant } from "@galaxy-io/dls/feedback/Alert";
import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";
import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import SearchInput from "@galaxy-io/dls/inputs/SearchInput";
import ToggleInput, {
  ToggleInputSize,
  ToggleInputVariant,
} from "@galaxy-io/dls/inputs/ToggleInput";
import Box, { BoxVariant } from "@galaxy-io/dls/layout/Box";
import Divider from "@galaxy-io/dls/layout/Divider";
import EmptyLayout from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { AlignItems, FlexDirection, FlexWrap } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import InfiniteTable from "@galaxy-io/dls/table/InfiniteTable";
import type { TableColumn } from "@galaxy-io/dls/table/types";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { isSearchMatch } from "@galaxy-io/dls/utils/search";

import {
  usePipelineCanvasActions,
  usePipelineCanvasReadOnly,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import PipelineSchemaDecisions from "@/pages/pipelines/schema/PipelineSchemaDecisions";
import PipelineSchemaIcon from "@/pages/pipelines/schema/PipelineSchemaIcon";
import PipelineSchemaReviewActions from "@/pages/pipelines/schema/PipelineSchemaReviewActions";
import { useSchemaReviewModal } from "@/pages/pipelines/schema/PipelineSchemaReviewProvider";
import {
  isBlocked,
  type ReviewRow,
  useSchemaReviews,
} from "@/pages/pipelines/schema/useSchemaReviews";

import { useFilamentSearchUpdate, usePipelineSchemaSearch } from "@/module/hooks";
import type { PipelineSchemaSearch } from "@/module/schemas";

import { LIST_SEARCH_DEBOUNCE_MS } from "@/constants";

import { getErrorMessage } from "@/utils/errors";

type View = "tables" | "history";

const ReviewStatus = ({ row, label }: { row: ReviewRow; label: string }) => {
  const modal = useSchemaReviewModal();
  if (!row.pending || !modal) return <Text size={TextSize.BODY_SM}>{label}</Text>;
  return (
    <Button
      label={label}
      ariaLabel={`Review ${row.resource}`}
      variant={ButtonVariant.TERTIARY}
      size={ButtonSize.SMALL}
      onClick={(event) => {
        event.stopPropagation();
        modal.open(row);
      }}
    />
  );
};
const destinationName = (row: ReviewRow) =>
  row.revision?.destination || row.edge.data?.destinationResource || row.resource;

const columns: TableColumn<ReviewRow>[] = [
  {
    id: "resource",
    header: "Table",
    isRowHeader: true,
    cell: ({ row }) => (
      <Text family={FontFamily.MONO} size={TextSize.BODY_SM} lineClamp={1}>
        {row.resource}
      </Text>
    ),
  },
  {
    id: "status",
    header: "Status",
    width: 164,
    cell: ({ row }) => {
      const blocked = row.pending && isBlocked(row);
      const label = row.ignored
        ? "Ignored"
        : blocked
          ? "Blocked"
          : row.pending
            ? "Review needed"
            : row.state
              ? row.state.charAt(0).toUpperCase() + row.state.slice(1)
              : row.discovered
                ? "Automatic"
                : row.revision?.outcome === "prepared"
                  ? "Prepared"
                  : row.revision?.outcome === "checked"
                    ? "Checked"
                    : "Configured";
      return (
        <Flex gap={8} alignItems={AlignItems.CENTER}>
          <PipelineSchemaIcon kind={label.toLowerCase()} />
          <ReviewStatus row={row} label={label} />
        </Flex>
      );
    },
  },
  {
    id: "destination",
    header: "Destination",
    cell: ({ row }) => (
      <Text
        family={FontFamily.MONO}
        size={TextSize.BODY_SM}
        variant={TextVariant.SECONDARY}
        lineClamp={1}
      >
        {destinationName(row)}
      </Text>
    ),
  },
  {
    id: "policy",
    header: "Review",
    width: 140,
    cell: ({ row }) => (
      <Text size={TextSize.BODY_SM}>
        {row.discovered
          ? "Table discovery"
          : row.edge.data?.reviewSchema
            ? "Manual"
            : "Sink policy"}
      </Text>
    ),
  },
  {
    id: "changes",
    header: "Changes",
    width: 110,
    align: "right",
    cell: ({ row }) => (
      <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
        {row.revision?.policy === "review" ? "New table" : (row.revision?.proposals.length ?? "—")}
      </Text>
    ),
  },
];

const PipelineSchemaPage: FC = () => {
  const check = useSchemaReviewModal()?.check;
  const { edges } = usePipelineCanvasState();
  const { setEdgeConfig } = usePipelineCanvasActions();
  const readOnly = usePipelineCanvasReadOnly();
  const hourly = edges.some((edge) => edge.data?.hourlySchemaCheck);
  const setHourly = (value: boolean) => {
    for (const edge of edges)
      if (edge.data && !!edge.data.hourlySchemaCheck !== value)
        setEdgeConfig(edge.id, { ...edge.data, hourlySchemaCheck: value });
  };
  const { schemaView: view = "tables", schemaSearch: search = "" } = usePipelineSchemaSearch();
  const updateSearch = useFilamentSearchUpdate<PipelineSchemaSearch>();
  const { rows, isLoading, isError } = useSchemaReviews(false);
  const visible = rows.filter(
    (row) => isSearchMatch(search, row.resource) || isSearchMatch(search, destinationName(row)),
  );
  return (
    <Flex direction={FlexDirection.COLUMN} grow={1} basis={0} minHeight={0} fillWidth>
      <Flex
        wrap={FlexWrap.WRAP}
        alignItems={AlignItems.CENTER}
        gap={12}
        padding={[12, 16]}
        fillWidth
      >
        <ToggleInput<View>
          ariaLabel="Schema view"
          options={[
            { id: "tables", icon: TableIcon, label: "Tables" },
            { id: "history", icon: ClockCounterClockwiseIcon, label: "History" },
          ]}
          value={view}
          onChange={(next) => {
            void updateSearch((prev) => ({
              ...prev,
              schemaSearch: undefined,
              schemaView: next === "history" ? next : undefined,
            }));
          }}
          size={ToggleInputSize.MEDIUM}
          variant={ToggleInputVariant.PRIMARY}
        />
        {view === "tables" && (
          <FlexItem basis={208}>
            <SearchInput
              key={view}
              ariaLabel="Search tables"
              placeholder="Search tables..."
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
        )}
        <FlexItem grow={1} />
        <FlexItem shrink={0}>
          <CheckboxInput
            label="Check hourly"
            isChecked={hourly}
            isDisabled={readOnly || !edges.length}
            onChange={setHourly}
          />
        </FlexItem>
        {check && (
          <Button
            variant={ButtonVariant.SECONDARY}
            icon={ArrowsClockwiseIcon}
            label={check.isError ? "Retry" : "Refresh"}
            isLoading={check.isFetching}
            onClick={() => void check.refetch({ cancelRefetch: false })}
          />
        )}
      </Flex>
      <Divider />
      {check?.isError && (
        <Alert
          variant={AlertVariant.WARNING}
          header="Schema check failed. Results may be outdated."
        >
          {getErrorMessage(check.error, "Could not inspect the saved pipeline")}
        </Alert>
      )}
      {view === "history" ? (
        <PipelineSchemaDecisions />
      ) : isError ? (
        <EmptyLayout header="Could not load schema reviews" />
      ) : (
        <InfiniteTable<ReviewRow>
          key={view}
          ariaLabel="Tables"
          columns={columns}
          data={visible}
          getRowId={(row) => JSON.stringify([row.edge.id, row.resource])}
          isLoading={isLoading}
          renderExpandedRow={(row) => (
            <Box variant={BoxVariant.PRIMARY} fillWidth>
              <PipelineSchemaReviewActions row={row} />
            </Box>
          )}
          emptyState={
            search ? (
              <EmptyLayout header="No matching tables" />
            ) : (
              <EmptyLayout header="No tables configured" />
            )
          }
        />
      )}
    </Flex>
  );
};
export default PipelineSchemaPage;
