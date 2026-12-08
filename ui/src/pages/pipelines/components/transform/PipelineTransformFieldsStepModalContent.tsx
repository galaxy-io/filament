import { type FC, useState } from "react";

import { CodeIcon, FunctionIcon, TrashIcon } from "@phosphor-icons/react";
import { match } from "ts-pattern";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Alert from "@galaxy-io/dls/feedback/Alert";
import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Modal, { ModalSize } from "@galaxy-io/dls/modal/Modal";

import { usePipelineTransformFieldsValidation } from "@/pages/pipelines/components/transform/hooks/usePipelineTransformFieldsValidation";
import {
  PipelineTransformFieldsEditorContext,
  usePipelineTransformFieldsActions,
  usePipelineTransformFieldsEnvironment,
} from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import PipelineTransformFieldsStepCompute from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepCompute";
import PipelineTransformFieldsStepDrop from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepDrop";
import PipelineTransformFieldsStepRename from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepRename";
import PipelineTransformFieldsStepResult from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepResult";
import PipelineTransformFieldsStepSentence from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepSentence";
import PipelineTransformFieldsStepYaml from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepYaml";
import PipelineTransformFieldsSubject from "@/pages/pipelines/components/transform/PipelineTransformFieldsSubject";
import {
  type PipelineTransformFieldsDraft,
  TransformStepKind,
} from "@/pages/pipelines/components/transform/types";

interface PipelineTransformFieldsStepModalContentProps {
  draft: PipelineTransformFieldsDraft;
  isOpen: boolean;
}

const PipelineTransformFieldsStepModalContent: FC<PipelineTransformFieldsStepModalContentProps> = ({
  draft,
  isOpen,
}) => {
  const { isReadOnly } = usePipelineTransformFieldsEnvironment();
  const { setDraft, cancel, save, removeStep } = usePipelineTransformFieldsActions();
  const {
    editor,
    issues,
    warnings,
    pending,
    typeSummary,
    yaml,
    isComplete,
    isLoading,
    isSaveDisabled,
  } = usePipelineTransformFieldsValidation(draft, isOpen);
  const [isYamlOpen, setIsYamlOpen] = useState(false);
  const { id, step } = draft;
  const isNew = id === null;

  return (
    <Modal
      isOpen={isOpen}
      onOpenChange={(nextIsOpen) => {
        if (!nextIsOpen) cancel();
      }}
      icon={FunctionIcon}
      hasDividers
      size={ModalSize.MEDIUM}
      aside={
        isYamlOpen ? (
          <PipelineTransformFieldsStepYaml yaml={yaml} onClose={() => setIsYamlOpen(false)} />
        ) : null
      }
      header={isNew ? "Add step" : "Edit step"}
      footer={
        <Flex
          alignItems={AlignItems.CENTER}
          justifyContent={JustifyContent.SPACE_BETWEEN}
          gap={12}
          fillWidth
        >
          <FlexItem grow={1} minWidth={0}>
            <PipelineTransformFieldsStepResult
              step={step}
              columns={editor.columns}
              issues={issues}
              warnings={warnings}
              pending={pending}
              typeSummary={typeSummary}
              isComplete={isComplete}
              isLoading={isLoading}
            />
          </FlexItem>
          <Flex alignItems={AlignItems.CENTER} gap={8} shrink={0}>
            <Button
              icon={CodeIcon}
              variant={ButtonVariant.TERTIARY}
              onClick={() => setIsYamlOpen((prev) => !prev)}
              isActive={isYamlOpen}
              ariaLabel="YAML"
            />
            {id !== null && (
              <Button
                icon={TrashIcon}
                variant={ButtonVariant.SECONDARY}
                onClick={() => removeStep(id)}
                isDisabled={isReadOnly}
                ariaLabel="Delete step"
              />
            )}
            <Button label="Cancel" variant={ButtonVariant.SECONDARY} onClick={cancel} />
            <Button
              label={isNew ? "Add step" : "Update step"}
              onClick={save}
              isDisabled={isSaveDisabled}
              hotKeys={["mod", "enter"]}
              shouldBindHotKey={isOpen}
            />
          </Flex>
        </Flex>
      }
    >
      <PipelineTransformFieldsEditorContext.Provider value={editor}>
        <Flex alignItems={AlignItems.STRETCH} direction={FlexDirection.COLUMN} gap={8} fillWidth>
          <Alert color="blue">
            <PipelineTransformFieldsStepSentence step={step} />
          </Alert>
          <PipelineTransformFieldsSubject step={step} outputIndex={0} onChange={setDraft} />
          {match(step)
            .with({ kind: TransformStepKind.RENAME }, (rename) => (
              <PipelineTransformFieldsStepRename step={rename} onChange={setDraft} />
            ))
            .with({ kind: TransformStepKind.DROP }, (drop) => (
              <PipelineTransformFieldsStepDrop step={drop} onChange={setDraft} />
            ))
            .with({ kind: TransformStepKind.COMPUTE }, (compute) => (
              <PipelineTransformFieldsStepCompute step={compute} onChange={setDraft} />
            ))
            .with({ kind: TransformStepKind.ALCHEMY }, () => null)
            .exhaustive()}
        </Flex>
      </PipelineTransformFieldsEditorContext.Provider>
    </Modal>
  );
};

export default PipelineTransformFieldsStepModalContent;
