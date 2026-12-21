import type { FC } from "react";

import SelectInput from "@galaxy-io/dls/inputs/SelectInput";
import Flex, { FlexDirection } from "@galaxy-io/dls/layout/Flex";

import { ReadMode } from "@/gen/ingestion/v1/common_pb";

import { usePipelineCanvasEdgeConfig } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasEdgeConfig";
import { usePipelineCanvasPanelResourceOptions } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasPanelResourceOptions";
import PipelineCanvasPanelResourceCursorField from "@/pages/pipelines/canvas/panel/overview/resource/PipelineCanvasPanelResourceCursorField";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";

import { getEnumSelectValue, mapOptionIdToEnum } from "@/utils/select";

const PipelineSchemaTableRead: FC<{ edge: CanvasEdge; disabled: boolean }> = ({
  edge,
  disabled,
}) => {
  const options = usePipelineCanvasPanelResourceOptions(edge);
  const { readMode, readModeSelectOptions, handleReadModeChange, cursor, handleCursorChange } =
    usePipelineCanvasEdgeConfig(edge, options);
  if (!options.hasReadLevers) return null;
  return (
    <Flex direction={FlexDirection.COLUMN} gap={12} padding={16} fillWidth>
      <SelectInput
        label="Read mode"
        options={readModeSelectOptions}
        value={getEnumSelectValue(ReadMode, readMode)}
        isDisabled={disabled || options.isLoading}
        fillWidth
        onChange={(id) => {
          if (id !== null) handleReadModeChange(mapOptionIdToEnum(ReadMode, id));
        }}
      />
      {readMode === ReadMode.INCREMENTAL && !options.isManagedIncremental && (
        <PipelineCanvasPanelResourceCursorField
          value={cursor || options.defaultCursor}
          options={options.cursorOptions}
          isDisabled={disabled || options.isLoading}
          onChange={handleCursorChange}
        />
      )}
    </Flex>
  );
};
export default PipelineSchemaTableRead;
