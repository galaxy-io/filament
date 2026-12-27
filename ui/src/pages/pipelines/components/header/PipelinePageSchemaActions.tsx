import type { FC } from "react";

import { WarningIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Icon, { IconVariant, IconWeight } from "@galaxy-io/dls/icons/Icon";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { formatPipelineSchemaReviewLabel } from "@/pages/pipelines/components/schema/changes";
import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";
import { usePipelineSchemaCheck } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaCheck";

import { useFilamentFlowOpen } from "@/module/hooks";
import { Flow } from "@/module/types";

interface PipelinePageSchemaActionsProps {
  pipeline: Pipeline;
}

const PipelinePageSchemaActions: FC<PipelinePageSchemaActionsProps> = ({ pipeline }) => {
  const openFlow = useFilamentFlowOpen();
  const { changes, error } = usePipelineSchemaChanges(pipeline);
  const { error: checkError } = usePipelineSchemaCheck(pipeline);

  const icon = (
    <Icon component={WarningIcon} weight={IconWeight.FILL} variant={IconVariant.WARNING} />
  );

  if (changes.length > 0) {
    return (
      <Button
        label={formatPipelineSchemaReviewLabel(changes.length)}
        leading={icon}
        variant={ButtonVariant.SECONDARY}
        onClick={() => openFlow(Flow.REVIEW_SCHEMA)}
      />
    );
  }

  if (error || checkError) {
    return (
      <Button
        label="Schema check failed"
        leading={icon}
        variant={ButtonVariant.SECONDARY}
        onClick={() => openFlow(Flow.REVIEW_SCHEMA)}
      />
    );
  }

  return null;
};

export default PipelinePageSchemaActions;
