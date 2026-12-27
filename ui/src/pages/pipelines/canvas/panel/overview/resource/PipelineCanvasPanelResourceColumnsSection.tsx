import type { FC } from "react";

import { ColumnsIcon } from "@phosphor-icons/react";

import Box from "@galaxy-io/dls/layout/Box";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";

import type { ResourceColumn } from "@/gen/ingestion/v1/connectors_pb";

import { usePipelineCanvasEdgeSchema } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasEdgeSchema";
import PipelineCanvasPanelResourceSchemaTable from "@/pages/pipelines/canvas/panel/overview/resource/PipelineCanvasPanelResourceSchemaTable";
import PipelineCanvasPanelSection from "@/pages/pipelines/canvas/panel/PipelineCanvasPanelSection";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";
import PipelineResourceColumnsChip from "@/pages/pipelines/components/resource/PipelineResourceColumnsChip";
import PipelineResourceColumnsTable from "@/pages/pipelines/components/resource/PipelineResourceColumnsTable";

interface PipelineCanvasPanelResourceColumnsSectionProps {
  edge: CanvasEdge;
  columns: ResourceColumn[];
  selected: ResourceColumn["name"][];
  locked: ResourceColumn["name"][];
  isDisabled: boolean;
  error?: string;
  onChange: (selected: ResourceColumn["name"][]) => void;
}

const PipelineCanvasPanelResourceColumnsSection: FC<
  PipelineCanvasPanelResourceColumnsSectionProps
> = ({ edge, columns, selected, locked, isDisabled, error, onChange }) => {
  const schema = usePipelineCanvasEdgeSchema(edge);

  return (
    <PipelineCanvasPanelSection
      icon={ColumnsIcon}
      header="Columns"
      isEmpty={columns.length === 0}
      emptyHeader="No columns"
      emptyMessage="The source reported no columns for this resource."
      isOpenInitial={false}
      trailing={
        <PipelineResourceColumnsChip
          selectedCount={selected.length}
          totalCount={columns.length}
          isRaised
        />
      }
    >
      {error && (
        <Box padding={12}>
          <Text size={TextSize.BODY_SM} variant={TextVariant.ERROR}>
            {error}
          </Text>
        </Box>
      )}
      {schema ? (
        <PipelineCanvasPanelResourceSchemaTable
          schema={schema}
          columns={columns}
          selected={selected}
          locked={locked}
          isDisabled={isDisabled}
          onChange={onChange}
        />
      ) : (
        <PipelineResourceColumnsTable
          columns={columns}
          selected={selected}
          locked={locked}
          isDisabled={isDisabled}
          onChange={onChange}
        />
      )}
    </PipelineCanvasPanelSection>
  );
};

export default PipelineCanvasPanelResourceColumnsSection;
