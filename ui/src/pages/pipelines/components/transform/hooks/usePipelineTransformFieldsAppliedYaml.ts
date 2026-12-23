import { useMemo } from "react";

import { create } from "@bufbuild/protobuf";

import { ValidateTransformRequestSchema } from "@/gen/ingestion/v1/transformations_pb";

import { serializeTransformDefinition } from "@/pages/pipelines/components/transform/grammar/serialize";
import {
  usePipelineTransformFieldsEnvironment,
  usePipelineTransformFieldsState,
} from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";

import { useValidateTransformQuery } from "@/api/queries/transforms";

export const usePipelineTransformFieldsAppliedYaml = (): string | undefined => {
  const { steps } = usePipelineTransformFieldsState();
  const { resource, columnSelection, sourceConnectionId, grammarVersion } =
    usePipelineTransformFieldsEnvironment();
  const definition = useMemo(
    () => serializeTransformDefinition(resource, steps, grammarVersion),
    [resource, steps, grammarVersion],
  );
  const applied = useValidateTransformQuery({
    input: create(ValidateTransformRequestSchema, {
      sourceConnectionId,
      resource,
      transform: definition,
      columns: columnSelection,
    }),
    options: { enabled: sourceConnectionId !== "" && definition !== undefined },
  });
  return definition === undefined ? "" : applied.data?.yaml;
};
