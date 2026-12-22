import { type FC, useMemo } from "react";

import { styled } from "@linaria/react";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import InfiniteTable, { InfiniteTableSize } from "@galaxy-io/dls/table/InfiniteTable";
import type { TableColumn } from "@galaxy-io/dls/table/types";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import type { ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";

import { PIPELINE_RESOURCE_COLUMNS_TABLE_INSET } from "@/pages/pipelines/components/resource/constants";
import { formatPipelineSchemaColumnType } from "@/pages/pipelines/components/schema/changes";
import type { PipelineSchemaColumns } from "@/pages/pipelines/components/schema/types";

const SOURCE_COLUMN_WIDTH = 116;
const DESTINATION_COLUMN_WIDTH = 120;

const TypeChip = styled(Chip)`
  && {
    --gx-chip-padding: ${t.space[4]};
  }

  && * {
    font-family: ${t.font.mono.family};
    font-size: ${t.font.mono.size.body_sm};
    letter-spacing: normal;
  }
`;

interface SchemaTableRow {
  name: ResourceColumn["name"];
  source: string;
  destination: string;
  isSelected: boolean;
  isRemoved: boolean;
  isChanged: boolean;
}

const SCHEMA_TABLE_COLUMNS: TableColumn<SchemaTableRow>[] = [
  {
    id: "name",
    header: "Column",
    isRowHeader: true,
    cell: ({ row }) => (
      <Text
        size={TextSize.BODY_SM}
        family={FontFamily.MONO}
        variant={row.isSelected ? TextVariant.PRIMARY : TextVariant.TERTIARY}
        lineClamp={1}
      >
        {row.name}
      </Text>
    ),
  },
  {
    id: "source",
    header: "Source",
    width: SOURCE_COLUMN_WIDTH,
    cell: ({ row }) =>
      row.isRemoved ? (
        <Chip label="Removed" variant={ChipVariant.TERTIARY} size={ChipSize.SMALL} />
      ) : (
        <Text
          size={TextSize.BODY_SM}
          family={FontFamily.MONO}
          variant={TextVariant.TERTIARY}
          lineClamp={1}
        >
          {row.source}
        </Text>
      ),
  },
  {
    id: "destination",
    header: "Destination",
    width: DESTINATION_COLUMN_WIDTH,
    cell: ({ row }) => {
      if (!row.isSelected && !row.isRemoved) {
        return <Chip label="Excluded" variant={ChipVariant.TERTIARY} size={ChipSize.SMALL} />;
      }
      if (!row.destination) {
        return <Chip label="Pending" variant={ChipVariant.WARNING} size={ChipSize.SMALL} />;
      }
      if (row.isChanged) {
        return (
          <TypeChip label={row.destination} variant={ChipVariant.WARNING} size={ChipSize.SMALL} />
        );
      }
      return (
        <Text
          size={TextSize.BODY_SM}
          family={FontFamily.MONO}
          variant={TextVariant.TERTIARY}
          lineClamp={1}
        >
          {row.destination}
        </Text>
      );
    },
  },
];

interface PipelineCanvasPanelResourceSchemaTableProps {
  schema: PipelineSchemaColumns;
  columns: ResourceColumn[];
  selected: ResourceColumn["name"][];
  locked: ResourceColumn["name"][];
  isDisabled: boolean;
  onChange: (selected: ResourceColumn["name"][]) => void;
}

const PipelineCanvasPanelResourceSchemaTable: FC<PipelineCanvasPanelResourceSchemaTableProps> = ({
  schema,
  columns,
  selected,
  locked,
  isDisabled,
  onChange,
}) => {
  const rows = useMemo<SchemaTableRow[]>(() => {
    const names = new Set(columns.map((column) => column.name));
    const sourceByName = new Map(schema.source.map((column) => [column.name, column] as const));
    const destinationByName = new Map(
      schema.destination.map(
        (column) => [column.name, formatPipelineSchemaColumnType(column)] as const,
      ),
    );
    return [
      ...columns.map(({ name, nativeType, logicalType }) => {
        const source = sourceByName.get(name);
        return {
          name,
          source: source ? formatPipelineSchemaColumnType(source) : nativeType || logicalType,
          destination: destinationByName.get(name) ?? "",
          isSelected: selected.includes(name),
          isRemoved: false,
          isChanged: schema.changed.includes(name),
        };
      }),
      ...schema.removed
        .filter((column) => !names.has(column.name))
        .map((column) => ({
          name: column.name,
          source: "",
          destination: formatPipelineSchemaColumnType(column),
          isSelected: false,
          isRemoved: true,
          isChanged: schema.changed.includes(column.name),
        })),
    ];
  }, [columns, schema, selected]);

  const handleChange = (next: ResourceColumn["name"][]) => {
    const kept = columns
      .map((column) => column.name)
      .filter((name) => next.includes(name) || locked.includes(name));
    if (kept.length > 0) onChange(kept);
  };

  return (
    <InfiniteTable<SchemaTableRow>
      ariaLabel="Columns"
      columns={SCHEMA_TABLE_COLUMNS}
      data={rows}
      getRowId={(row) => row.name}
      size={InfiniteTableSize.SMALL}
      inset={PIPELINE_RESOURCE_COLUMNS_TABLE_INSET}
      value={selected}
      onChange={isDisabled ? undefined : handleChange}
      canSelectRow={(row) => !row.isRemoved && !locked.includes(row.name)}
      isSelectable
    />
  );
};

export default PipelineCanvasPanelResourceSchemaTable;
