import { type FC, useState } from "react";

import { CheckCircleIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import EmptyLayout from "@galaxy-io/dls/layout/EmptyLayout";
import Flex, { FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import PendingLayout from "@galaxy-io/dls/layout/PendingLayout";
import Modal, { ModalSize } from "@galaxy-io/dls/modal/Modal";
import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import {
  applyPipelineSchemaDecisions,
  canApprovePipelineSchemaChange,
  formatPipelineSchemaChangeCount,
} from "@/pages/pipelines/components/schema/changes";
import {
  PIPELINE_SCHEMA_REVIEW_TITLE,
  PIPELINE_SCHEMA_UNSAVED_HINT,
} from "@/pages/pipelines/components/schema/constants";
import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";
import { usePipelineSchemaSave } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaSave";
import { usePipelineSchemaTableDetails } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaTableDetails";
import { usePipelineSchemaTableEdit } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaTableEdit";
import PipelineSchemaReviewModalGroup from "@/pages/pipelines/components/schema/PipelineSchemaReviewModalGroup";
import type { PipelineSchemaChange } from "@/pages/pipelines/components/schema/types";
import { usePipelineHasUnsavedChanges } from "@/pages/pipelines/hooks/usePipelineHasUnsavedChanges";

import { useOverlaySession } from "@/hooks/useOverlaySession";

import { getErrorMessage } from "@/utils/errors";

interface PipelineSchemaReviewModalProps {
  isOpen: boolean;
  pipeline: Pipeline;
  onClose: () => void;
}

interface PipelineSchemaReviewModalState {
  skippedIds: PipelineSchemaChange["id"][];
  alternativeIds: PipelineSchemaChange["id"][];
}

const DEFAULT_STATE: PipelineSchemaReviewModalState = { skippedIds: [], alternativeIds: [] };

const PipelineSchemaReviewModalContent: FC<PipelineSchemaReviewModalProps> = ({
  isOpen,
  pipeline,
  onClose,
}) => {
  const { toast } = useToast();
  const [state, setState] = useState<PipelineSchemaReviewModalState>(DEFAULT_STATE);
  const { changes, groups, isLoading } = usePipelineSchemaChanges(pipeline);
  const tableDetails = usePipelineSchemaTableDetails(changes);
  const { save, isSaving } = usePipelineSchemaSave(pipeline);
  const editTable = usePipelineSchemaTableEdit();
  const hasUnsavedChanges = usePipelineHasUnsavedChanges();

  const decisions = changes
    .filter((change) => !state.skippedIds.includes(change.id))
    .map((change) => ({ change, isAlternative: state.alternativeIds.includes(change.id) }))
    .filter(({ change, isAlternative }) => canApprovePipelineSchemaChange(change, isAlternative));
  const approvedIds = new Set(decisions.map(({ change }) => change.id));

  const handleApprovedChange = (id: PipelineSchemaChange["id"], isApproved: boolean) =>
    setState((prev) => ({
      ...prev,
      skippedIds: isApproved
        ? prev.skippedIds.filter((skippedId) => skippedId !== id)
        : [...prev.skippedIds, id],
    }));

  const handleAlternativeChange = (id: PipelineSchemaChange["id"], isAlternative: boolean) =>
    setState((prev) => ({
      skippedIds: prev.skippedIds.filter((skippedId) => skippedId !== id),
      alternativeIds: isAlternative
        ? [...prev.alternativeIds, id]
        : prev.alternativeIds.filter((alternativeId) => alternativeId !== id),
    }));

  const handleApprove = () => {
    if (!pipeline.currentVersion?.graph) return;
    save(applyPipelineSchemaDecisions(pipeline.currentVersion.graph, decisions), {
      onSuccess: () => {
        toast({
          header: `${formatPipelineSchemaChangeCount(decisions.length)} approved`,
          description: "The next run applies them.",
          variant: ToastVariant.SUCCESS,
        });
        onClose();
      },
      onError: (error) =>
        toast({
          header: "Approve failed",
          description: getErrorMessage(error, "Failed to approve schema changes"),
          variant: ToastVariant.ERROR,
        }),
    });
  };

  const renderBody = () => {
    if (isLoading) return <PendingLayout />;
    if (!changes.length) {
      return (
        <EmptyLayout
          icon={CheckCircleIcon}
          header="Nothing to review"
          description="The destination matches the source."
        />
      );
    }
    return (
      <Flex direction={FlexDirection.COLUMN} fillWidth>
        {groups.map((group, index) => (
          <PipelineSchemaReviewModalGroup
            key={group.id}
            group={group}
            hasDivider={index > 0}
            tableDetail={tableDetails.get(group.resource)}
            approvedIds={approvedIds}
            alternativeIds={state.alternativeIds}
            onApprovedChange={handleApprovedChange}
            onAlternativeChange={handleAlternativeChange}
            onEditTable={() => editTable(group)}
          />
        ))}
      </Flex>
    );
  };

  return (
    <Modal
      isOpen={isOpen}
      header={PIPELINE_SCHEMA_REVIEW_TITLE}
      size={ModalSize.LARGE}
      isFlush
      hasDividers
      footer={
        <Flex justifyContent={JustifyContent.END} gap={8} fillWidth>
          <Button label="Cancel" variant={ButtonVariant.SECONDARY} onClick={onClose} />
          <Button
            label={
              decisions.length === changes.length
                ? "Approve all"
                : `Approve ${decisions.length} of ${changes.length}`
            }
            isDisabled={!decisions.length || hasUnsavedChanges}
            isLoading={isSaving}
            tooltip={hasUnsavedChanges ? PIPELINE_SCHEMA_UNSAVED_HINT : undefined}
            onClick={handleApprove}
          />
        </Flex>
      }
      onOpenChange={(isOpen) => {
        if (!isOpen) onClose();
      }}
    >
      {renderBody()}
    </Modal>
  );
};

const PipelineSchemaReviewModal: FC<PipelineSchemaReviewModalProps> = (props) => {
  const session = useOverlaySession(props.isOpen);

  if (!session) {
    return null;
  }

  return <PipelineSchemaReviewModalContent key={session} {...props} />;
};

export default PipelineSchemaReviewModal;
