import type { FC } from "react";

import { WarningIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Icon, { IconVariant, IconWeight } from "@galaxy-io/dls/icons/Icon";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { formatPipelineSchemaReviewLabel } from "@/pages/pipelines/components/schema/changes";
import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";
import { usePipelineSchemaSupport } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaSupport";
import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";

import { useFilamentFlowOpen } from "@/module/hooks";
import { Flow } from "@/module/types";

import { useCheckPipelineSchemaQuery } from "@/api/queries/schema_reviews";

import { getErrorMessage } from "@/utils/errors";

interface PipelinePageSchemaActionsProps {
  pipeline: Pipeline;
}

const PipelinePageSchemaActions: FC<PipelinePageSchemaActionsProps> = ({ pipeline }) => {
  const openFlow = useFilamentFlowOpen();
  const { changes } = usePipelineSchemaChanges(pipeline);
  const { canCheck } = usePipelineSchemaSupport(pipeline);
  const version = pipeline.currentVersion;
  const isEnabled = canCheck && getPipelineSchemaRules(version?.graph).mode !== null;
  const { error, isFetching, refetch } = useCheckPipelineSchemaQuery({
    pipelineId: pipeline.id,
    versionId: version?.id ?? "",
    enabled: isEnabled,
  });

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

  if (isEnabled && error) {
    return (
      <Button
        label="Retry schema check"
        leading={icon}
        variant={ButtonVariant.SECONDARY}
        tooltip={getErrorMessage(error, "The schema check failed")}
        isLoading={isFetching}
        onClick={() => void refetch()}
      />
    );
  }

  return null;
};

export default PipelinePageSchemaActions;
