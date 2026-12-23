import { type FC, useState } from "react";

import { create } from "@bufbuild/protobuf";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";
import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";
import Widget from "@galaxy-io/dls/widget/Widget";

import { UpdatePipelineRequestSchema } from "@/gen/ingestion/v1/pipelines_pb";

import { usePipelineParams } from "@/module/hooks";

import {
  createGetPipelineInput,
  useSuspenseGetPipelineQuery,
  useUpdatePipelineMutation,
} from "@/api/queries/pipelines";

import { getErrorMessage } from "@/utils/errors";

const PipelineSettingsPageConformance: FC = () => {
  const { id } = usePipelineParams();
  const { toast } = useToast();
  const { data } = useSuspenseGetPipelineQuery({ input: createGetPipelineInput(id) });
  const { mutate: updatePipeline, isPending: isSaving, error, reset } = useUpdatePipelineMutation();
  const pipeline = data.pipeline;
  const [disableConformance, setDisableConformance] = useState(
    () => pipeline?.disableConformance ?? false,
  );

  if (!pipeline) return null;

  const hasChanges = disableConformance !== (pipeline.disableConformance ?? false);

  const handleSave = () => {
    updatePipeline(
      create(UpdatePipelineRequestSchema, {
        pipelineId: pipeline.id,
        name: pipeline.name,
        description: pipeline.description,
        disableConformance,
      }),
      {
        onSuccess: () => toast({ header: "Type conformance saved", variant: ToastVariant.SUCCESS }),
      },
    );
  };

  return (
    <Widget isCollapsible header="Type conformance">
      <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={12} fillWidth>
        <CheckboxInput
          label="Disable conformance"
          description="Fail the resource at the first value that needs adjustment. By default, History counts adjusted values under Altered."
          isChecked={disableConformance}
          onChange={setDisableConformance}
        />
        {error && (
          <Flex direction={FlexDirection.COLUMN} gap={4} fillWidth>
            <Text variant={TextVariant.ERROR}>Failed to save type conformance</Text>
            <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
              {getErrorMessage(error, "Save failed")}
            </Text>
          </Flex>
        )}
        <Flex justifyContent={JustifyContent.END} gap={8} fillWidth>
          <Button
            label="Cancel"
            variant={ButtonVariant.SECONDARY}
            isDisabled={(!hasChanges && !error) || isSaving}
            onClick={() => {
              reset();
              setDisableConformance(pipeline.disableConformance ?? false);
            }}
          />
          <Button label="Save" isDisabled={!hasChanges} isLoading={isSaving} onClick={handleSave} />
        </Flex>
      </Flex>
    </Widget>
  );
};

export default PipelineSettingsPageConformance;
