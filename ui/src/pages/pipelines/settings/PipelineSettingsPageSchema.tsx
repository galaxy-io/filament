import { type FC, useState } from "react";

import { create } from "@bufbuild/protobuf";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Text, { TextVariant } from "@galaxy-io/dls/text/Text";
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
  getPipelineSchemaRules,
  hasPipelineSchemaDiscovery,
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
  const needsResources = hasChanges && !hasPipelineSchemaDiscovery(graph);
  const {
    data: discovered,
    error: discoverError,
    isLoading: isDiscovering,
  } = useDiscoverResourcesQuery({
    input: create(DiscoverResourcesRequestSchema, { connectionId: sourceConnectionId }),
    options: { ...PROBE_QUERY_OPTIONS, enabled: needsResources && sourceConnectionId !== "" },
  });

  if (!graph?.edges.length || isLoading) return null;

  if (!isSupported) {
    return (
      <Widget isCollapsible header={PIPELINE_SCHEMA_HEADER}>
        <Text variant={TextVariant.SECONDARY}>
          Available when the source and sink are Postgres or MySQL.
        </Text>
      </Widget>
    );
  }

  const blockedReason =
    (hasUnsavedChanges && PIPELINE_SCHEMA_UNSAVED_HINT) ||
    (needsResources &&
      discoverError &&
      getErrorMessage(discoverError, "The source tables could not be read"));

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
      <PipelineSchemaRulesFields rules={rules} canCheckHourly={canCheck} onChange={setRules}>
        <Button
          label="Cancel"
          variant={ButtonVariant.SECONDARY}
          isDisabled={!hasChanges || isSaving}
          onClick={() => setRules(savedRules)}
        />
        <Button
          label="Save"
          isDisabled={!hasChanges || !!blockedReason}
          isLoading={isSaving || (needsResources && isDiscovering)}
          tooltip={blockedReason || undefined}
          onClick={handleSave}
        />
      </PipelineSchemaRulesFields>
    </Widget>
  );
};

export default PipelineSettingsPageSchema;
