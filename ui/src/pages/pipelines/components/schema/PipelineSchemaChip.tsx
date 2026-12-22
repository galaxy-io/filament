import type { FC } from "react";

import pluralize from "pluralize";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";

interface PipelineSchemaChipProps {
  pipeline: Pipeline;
}

const PipelineSchemaChip: FC<PipelineSchemaChipProps> = ({ pipeline }) => {
  const { changes } = usePipelineSchemaChanges(pipeline);

  if (!changes.length) {
    return null;
  }

  return (
    <Chip
      label={pluralize("schema change", changes.length, true)}
      variant={ChipVariant.WARNING}
      size={ChipSize.SMALL}
    />
  );
};

export default PipelineSchemaChip;
