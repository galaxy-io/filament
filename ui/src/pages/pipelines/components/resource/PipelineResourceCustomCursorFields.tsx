import type { FC } from "react";

import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import TextInput from "@galaxy-io/dls/inputs/TextInput";

import type { ResourceCursorConfig } from "@/gen/ingestion/v1/pipelines_pb";

interface PipelineResourceCustomCursorFieldsProps {
  expression: ResourceCursorConfig["expression"];
  start: ResourceCursorConfig["start"];
  isDisabled: boolean;
  onExpressionChange: (expression: ResourceCursorConfig["expression"]) => void;
  onStartChange: (start: ResourceCursorConfig["start"]) => void;
}

const PipelineResourceCustomCursorFields: FC<PipelineResourceCustomCursorFieldsProps> = ({
  expression,
  start,
  isDisabled,
  onExpressionChange,
  onStartChange,
}) => (
  <>
    <TextInput
      label="Expression"
      labelTooltip="SQL over the table's columns, used in place of the cursor column."
      value={expression}
      onChange={onExpressionChange}
      placeholder="COALESCE(updated_at, created_at)..."
      isDisabled={isDisabled}
      variant={InputVariant.TERTIARY}
      fillWidth
    />
    <TextInput
      label="Start after"
      labelTooltip="The first run skips the backfill and reads rows above this value."
      value={start}
      onChange={onStartChange}
      placeholder="2026-01-01T00:00:00..."
      isDisabled={isDisabled}
      variant={InputVariant.TERTIARY}
      fillWidth
    />
  </>
);

export default PipelineResourceCustomCursorFields;
