import { type FC, useState } from "react";

import { create } from "@bufbuild/protobuf";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";
import Widget from "@galaxy-io/dls/widget/Widget";

import { DiscoverResourcesRequestSchema } from "@/gen/ingestion/v1/connectors_pb";
import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import {
  PIPELINE_SCHEMA_HEADER,
  PIPELINE_SCHEMA_UNSAVED_HINT,
} from "@/pages/pipelines/components/schema/constants";
import { usePipelineSchemaSave } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaSave";
import { usePipelineSchemaSupport } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaSupport";
import PipelineSchemaRulesFields from "@/pages/pipelines/components/schema/PipelineSchemaRulesFields";
import {
  applyPipelineSchemaRules,
  canReviewPipelineSchema,
  getPipelineSchemaRules,
  hasPipelineSchemaDiscovery,
  hasPipelineSchemaGap,
} from "@/pages/pipelines/components/schema/rules";
import type { PipelineSchemaRules } from "@/pages/pipelines/components/schema/types";
import { usePipelineHasUnsavedChanges } from "@/pages/pipelines/hooks/usePipelineHasUnsavedChanges";

import { useDiscoverResourcesQuery } from "@/api/queries/connectors";
import { PROBE_QUERY_OPTIONS } from "@/api/queries/constants";

import { getErrorMessage } from "@/utils/errors";

interface PipelineSettingsPageSchemaProps {
  pipeline: Pipeline;
}

const PipelineSettingsPageSchema: FC<PipelineSettingsPageSchemaProps> = ({ pipeline }) => {
  const { toast } = useToast();
  const graph = pipeline.currentVersion?.graph;
  const savedRules = getPipelineSchemaRules(graph);
  const [rules, setRules] = useState<PipelineSchemaRules>(savedRules);
  const { save, isSaving } = usePipelineSchemaSave(pipeline);
  const hasUnsavedChanges = usePipelineHasUnsavedChanges();
  const { nodeIds, sourceConnectionId, isSupported, isLoading, canCheck } =
    usePipelineSchemaSupport(pipeline);

  const hasChanges = rules.mode !== savedRules.mode || rules.isHourly !== savedRules.isHourly;
  const hasGap = !!graph && hasPipelineSchemaGap(graph, nodeIds);
  const canSave = hasChanges || hasGap;
  const needsResources = canSave && !hasPipelineSchemaDiscovery(graph);
  const {
    data: discovered,
    error: discoverError,
    isFetching: isDiscovering,
    refetch: retryDiscover,
  } = useDiscoverResourcesQuery({
    input: create(DiscoverResourcesRequestSchema, { connectionId: sourceConnectionId }),
    options: { ...PROBE_QUERY_OPTIONS, enabled: needsResources && sourceConnectionId !== "" },
  });

  if (!graph?.edges.length || isLoading || !isSupported) return null;

  const hasDiscoverError = needsResources && !!discoverError;

  const handleSave = () => {
    save(
      applyPipelineSchemaRules({
        graph,
        rules,
        nodeIds,
        resources: (discovered?.resources ?? []).map((resource) => resource.name),
      }),
      {
        onSuccess: () => toast({ header: "Schema changes saved", variant: ToastVariant.SUCCESS }),
        onError: (error) =>
          toast({
            header: "Save failed",
            description: getErrorMessage(error, "Failed to save schema changes"),
            variant: ToastVariant.ERROR,
          }),
      },
    );
  };

  return (
    <Widget isCollapsible defaultIsOpen={savedRules.mode !== null} header={PIPELINE_SCHEMA_HEADER}>
      <Flex alignItems={AlignItems.STRETCH} direction={FlexDirection.COLUMN} gap={12} fillWidth>
        {hasGap && (
          <Text variant={TextVariant.WARNING}>
            Some tables have no rule yet. Save to apply this one to them.
          </Text>
        )}
        {hasDiscoverError && (
          <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={4} fillWidth>
            <Text variant={TextVariant.ERROR}>Failed to read the source tables</Text>
            <Text size={TextSize.BODY_SM} family={FontFamily.MONO} isSelectable>
              {getErrorMessage(discoverError, "Discovery failed")}
            </Text>
          </Flex>
        )}
        <PipelineSchemaRulesFields
          rules={rules}
          canAsk={canReviewPipelineSchema(graph, nodeIds)}
          canCheckHourly={canCheck}
          onChange={setRules}
        >
          <Button
            label="Cancel"
            variant={ButtonVariant.SECONDARY}
            isDisabled={!hasChanges || isSaving}
            onClick={() => setRules(savedRules)}
          />
          {hasDiscoverError ? (
            <Button
              label="Try again"
              isLoading={isDiscovering}
              onClick={() => void retryDiscover()}
            />
          ) : (
            <Button
              label="Save"
              isDisabled={!canSave || hasUnsavedChanges}
              isLoading={isSaving || (needsResources && isDiscovering)}
              tooltip={hasUnsavedChanges ? PIPELINE_SCHEMA_UNSAVED_HINT : undefined}
              onClick={handleSave}
            />
          )}
        </PipelineSchemaRulesFields>
      </Flex>
    </Widget>
  );
};

export default PipelineSettingsPageSchema;
