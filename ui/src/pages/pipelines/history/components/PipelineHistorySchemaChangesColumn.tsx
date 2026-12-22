import type { FC } from "react";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";

import { summarizePipelineHistoryRunChanges } from "@/pages/pipelines/history/schema";
import type { PipelineHistorySchemaChange } from "@/pages/pipelines/history/types";

interface PipelineHistorySchemaChangesColumnProps {
  changes: PipelineHistorySchemaChange[];
}

const PipelineHistorySchemaChangesColumn: FC<PipelineHistorySchemaChangesColumnProps> = ({
  changes,
}) => {
  const summary = summarizePipelineHistoryRunChanges(changes);

  if (!summary) {
    return (
      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
        {EMPTY_VALUE}
      </Text>
    );
  }

  return (
    <Chip
      label={summary.label}
      variant={summary.isOpen ? ChipVariant.WARNING : ChipVariant.SECONDARY}
      size={ChipSize.SMALL}
    />
  );
};

export default PipelineHistorySchemaChangesColumn;
