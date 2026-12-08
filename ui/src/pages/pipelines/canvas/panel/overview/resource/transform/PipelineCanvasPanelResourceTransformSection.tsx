import { type FC, useState } from "react";

import { FunctionIcon, PlusIcon } from "@phosphor-icons/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";

import {
  PIPELINE_CANVAS_PANEL_RESOURCE_TRANSFORM_EMPTY_HEADER,
  PIPELINE_CANVAS_PANEL_RESOURCE_TRANSFORM_EMPTY_MESSAGE,
  PIPELINE_CANVAS_PANEL_RESOURCE_TRANSFORM_HEADER,
} from "@/pages/pipelines/canvas/panel/overview/resource/transform/constants";
import PipelineCanvasPanelSection from "@/pages/pipelines/canvas/panel/PipelineCanvasPanelSection";
import {
  usePipelineTransformFieldsActions,
  usePipelineTransformFieldsEnvironment,
  usePipelineTransformFieldsState,
} from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import PipelineTransformFieldsStepModal from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepModal";
import PipelineTransformFieldsSteps from "@/pages/pipelines/components/transform/PipelineTransformFieldsSteps";

const PipelineCanvasPanelResourceTransformSection: FC = () => {
  const { steps } = usePipelineTransformFieldsState();
  const { openNew } = usePipelineTransformFieldsActions();
  const { isReadOnly } = usePipelineTransformFieldsEnvironment();
  const [isOpen, setIsOpen] = useState(true);
  const hasContent = steps.length > 0;
  const handleAddStep = () => {
    setIsOpen(true);
    openNew();
  };

  return (
    <>
      <PipelineCanvasPanelSection
        icon={FunctionIcon}
        header={PIPELINE_CANVAS_PANEL_RESOURCE_TRANSFORM_HEADER}
        isEmpty={!hasContent}
        emptyHeader={PIPELINE_CANVAS_PANEL_RESOURCE_TRANSFORM_EMPTY_HEADER}
        emptyMessage={PIPELINE_CANVAS_PANEL_RESOURCE_TRANSFORM_EMPTY_MESSAGE}
        emptyActions={
          isReadOnly ? undefined : (
            <Button
              label="Add step"
              icon={PlusIcon}
              size={ButtonSize.SMALL}
              onClick={handleAddStep}
            />
          )
        }
        isOpen={isOpen}
        onToggle={() => setIsOpen((prev) => !prev)}
        trailing={
          isReadOnly || !hasContent ? undefined : (
            <Button
              label="Add step"
              icon={PlusIcon}
              variant={ButtonVariant.SECONDARY}
              size={ButtonSize.SMALL}
              onClick={handleAddStep}
            />
          )
        }
      >
        <PipelineTransformFieldsSteps />
      </PipelineCanvasPanelSection>
      <PipelineTransformFieldsStepModal />
    </>
  );
};

export default PipelineCanvasPanelResourceTransformSection;
