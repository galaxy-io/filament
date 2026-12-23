import type { FC } from "react";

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
    <Text
      size={TextSize.BODY_SM}
      variant={summary.isOpen ? TextVariant.WARNING : TextVariant.PRIMARY}
      lineClamp={1}
    >
      {summary.label}
    </Text>
  );
};

export default PipelineHistorySchemaChangesColumn;
