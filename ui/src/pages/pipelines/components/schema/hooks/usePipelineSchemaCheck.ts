import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { usePipelineSchemaSupport } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaSupport";
import { getPipelineSchemaRules } from "@/pages/pipelines/components/schema/rules";

import { useCheckPipelineSchemaQuery } from "@/api/queries/schema_reviews";

export const usePipelineSchemaCheck = (pipeline: Pipeline) => {
  const { canCheck } = usePipelineSchemaSupport(pipeline);
  const version = pipeline.currentVersion;
  const isEnabled = canCheck && getPipelineSchemaRules(version?.graph).mode !== null;
  const { error, isFetching, refetch } = useCheckPipelineSchemaQuery({
    pipelineId: pipeline.id,
    versionId: version?.id ?? "",
    enabled: isEnabled,
  });

  return { error: isEnabled ? error : null, isFetching, refetch };
};
