import { type FC, type ReactNode, useMemo, useState } from "react";

import { ArrowRightIcon, ColumnsIcon, GitDiffIcon, KeyIcon } from "@phosphor-icons/react";

import Alert, { AlertVariant } from "@galaxy-io/dls/feedback/Alert";
import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import ToggleInput, {
  ToggleInputSize,
  ToggleInputVariant,
} from "@galaxy-io/dls/inputs/ToggleInput";
import Box, { BoxVariant } from "@galaxy-io/dls/layout/Box";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import InfiniteTable, { InfiniteTableSize } from "@galaxy-io/dls/table/InfiniteTable";
import type { TableColumn } from "@galaxy-io/dls/table/types";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";

import type { SchemaColumn, SchemaRevision } from "@/gen/ingestion/v1/runs_pb";

interface Comparison {
  name: string;
  compareDestination: boolean;
  source?: SchemaColumn;
  destinationBefore?: SchemaColumn;
  landed?: SchemaColumn;
}

const fields = ["source", "destinationBefore", "landed"] as const;
const headers = {
  source: "Source",
  destinationBefore: "Destination before",
  landed: "Planned output",
};

const formatType = (column: SchemaColumn) => {
  if (column.resolutionMicros) return `${column.type} · ${column.resolutionMicros} µs`;
  const size = column.precision
    ? `(${column.precision}, ${column.scale})`
    : column.length
      ? `(${column.length})`
      : "";
  return column.type + size;
};

const columns: TableColumn<Comparison>[] = [
  {
    id: "name",
    header: "Column",
    isRowHeader: true,
    cell: ({ row }) => (
      <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
        {row.name}
      </Text>
    ),
  },
  ...fields.map((id) => ({
    id,
    header: headers[id],
    cell: ({ row }: { row: Comparison }) => {
      const field = row[id];
      const previous = row.destinationBefore;
      const changed =
        id === "landed" &&
        field &&
        row.compareDestination &&
        (!previous ||
          formatType(field) !== formatType(previous) ||
          field.nullable !== previous.nullable ||
          field.primaryKey !== previous.primaryKey);
      return (
        <Flex gap={4} alignItems={AlignItems.CENTER}>
          <Text
            family={FontFamily.MONO}
            size={TextSize.BODY_SM}
            variant={
              changed ? TextVariant.SUCCESS : field ? TextVariant.SECONDARY : TextVariant.TERTIARY
            }
            lineClamp={1}
          >
            {field ? formatType(field) : EMPTY_VALUE}
          </Text>
          {field?.primaryKey && (
            <Icon
              component={KeyIcon}
              size={12}
              variant={IconVariant.TERTIARY}
              tooltip="Primary key"
            />
          )}
          {field && !field.nullable && (
            <Text size={TextSize.CAPTION} variant={TextVariant.TERTIARY}>
              Not null
            </Text>
          )}
        </Flex>
      );
    },
  })),
];

interface PipelineSchemaDetailsProps {
  revision: SchemaRevision;
  renderDecision?: (name: string) => ReactNode;
}

const PipelineSchemaDetails: FC<PipelineSchemaDetailsProps> = ({ revision, renderDecision }) => {
  const [view, setView] = useState<"columns" | "changes">("columns");
  const rows = useMemo(() => {
    const byName = new Map<string, Comparison>();
    for (const id of fields) {
      for (const field of revision[id]) {
        const row: Comparison = byName.get(field.name) ?? {
          name: field.name,
          compareDestination: revision.inspected && revision.outcome === "prepared",
        };
        row[id] = field;
        byName.set(field.name, row);
      }
    }
    return Array.from(byName.values());
  }, [revision]);
  const pending = revision.reviewState === "pending";
  const showChanges = revision.changes.length > 0 && (view === "changes" || !rows.length);
  const renamed = revision.destination !== revision.resource;
  return (
    <Box variant={BoxVariant.PRIMARY} fillWidth>
      {(pending || renamed || !revision.inspected || revision.changes.length > 0) && (
        <>
          {pending && (
            <Alert variant={AlertVariant.WARNING}>
              This table was held during the run. Review the open changes in Tables.
            </Alert>
          )}
          <Flex alignItems={AlignItems.CENTER} gap={12} padding={[8, 16]} fillWidth>
            {revision.changes.length > 0 && rows.length > 0 && (
              <ToggleInput<"columns" | "changes">
                ariaLabel="Schema details"
                options={[
                  { id: "columns", label: "Columns", icon: ColumnsIcon },
                  { id: "changes", label: "Changes", icon: GitDiffIcon },
                ]}
                value={view}
                onChange={setView}
                size={ToggleInputSize.SMALL}
                variant={ToggleInputVariant.PRIMARY}
              />
            )}
            {renamed && (
              <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
                {revision.resource} → {revision.destination}
              </Text>
            )}
            {!revision.inspected && (
              <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
                Destination not inspected
              </Text>
            )}
          </Flex>
          {(rows.length > 0 || showChanges) && <Divider />}
        </>
      )}
      {showChanges ? (
        <Flex
          direction={FlexDirection.COLUMN}
          alignItems={AlignItems.START}
          gap={8}
          padding={[12, 16]}
          fillWidth
        >
          {Array.from(new Set(revision.changes)).map((note) => (
            <Flex key={note} alignItems={AlignItems.CENTER} gap={8}>
              <Icon component={ArrowRightIcon} size={12} variant={IconVariant.TERTIARY} />
              <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                {note}
              </Text>
            </Flex>
          ))}
        </Flex>
      ) : (
        rows.length > 0 && (
          <InfiniteTable<Comparison>
            ariaLabel={`Columns for ${revision.resource}`}
            size={InfiniteTableSize.SMALL}
            data={rows}
            columns={
              renderDecision
                ? [
                    ...columns,
                    {
                      id: "decision",
                      header: "Decision",
                      width: 154,
                      cell: ({ row }) => renderDecision(row.name),
                    },
                  ]
                : columns
            }
            getRowId={(row) => row.name}
            inset={4}
          />
        )
      )}
    </Box>
  );
};
export default PipelineSchemaDetails;
