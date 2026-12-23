import type { FC } from "react";

import { InputVariant } from "@galaxy-io/dls/inputs/Input";
import TextInput from "@galaxy-io/dls/inputs/TextInput";

import type { ResourceCursorConfig } from "@/gen/ingestion/v1/pipelines_pb";

interface PipelineResourceCursorStartFieldProps {
  value: ResourceCursorConfig["start"];
  isDisabled: boolean;
  onChange: (start: ResourceCursorConfig["start"]) => void;
}

const PipelineResourceCursorStartField: FC<PipelineResourceCursorStartFieldProps> = ({
  value,
  isDisabled,
  onChange,
}) => (
  <TextInput
    label="Start after"
    labelTooltip="The first run skips the backfill and reads rows whose cursor is above this value."
    value={value}
    onChange={onChange}
    placeholder="2026-01-01T00:00:00..."
    isDisabled={isDisabled}
    variant={InputVariant.TERTIARY}
    fillWidth
  />
);

export default PipelineResourceCursorStartField;
