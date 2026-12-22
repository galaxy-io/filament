import type { FC, KeyboardEvent } from "react";

import { styled } from "@linaria/react";
import { CheckCircleIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import EmptyLayout from "@galaxy-io/dls/layout/EmptyLayout";
import ErrorLayout from "@galaxy-io/dls/layout/ErrorLayout";
import Flex, { FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import PendingLayout from "@galaxy-io/dls/layout/PendingLayout";
import Modal, { ModalSize } from "@galaxy-io/dls/modal/Modal";
import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import {
  applyPipelineSchemaDecisions,
  formatPipelineSchemaChangeCount,
} from "@/pages/pipelines/components/schema/changes";
import {
  PIPELINE_SCHEMA_REVIEW_TITLE,
  PIPELINE_SCHEMA_UNSAVED_HINT,
} from "@/pages/pipelines/components/schema/constants";
import { usePipelineSchemaChanges } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaChanges";
import { usePipelineSchemaCheck } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaCheck";
import { usePipelineSchemaDecisions } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaDecisions";
import { usePipelineSchemaSave } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaSave";
import { usePipelineSchemaTableDetails } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaTableDetails";
import { usePipelineSchemaTableEdit } from "@/pages/pipelines/components/schema/hooks/usePipelineSchemaTableEdit";
import PipelineSchemaReviewModalGroup from "@/pages/pipelines/components/schema/PipelineSchemaReviewModalGroup";
import { usePipelineHasUnsavedChanges } from "@/pages/pipelines/hooks/usePipelineHasUnsavedChanges";

import { useOverlaySession } from "@/hooks/useOverlaySession";

import { getErrorMessage } from "@/utils/errors";

const PipelineSchemaReviewModalList = styled.div`
  width: 100%;
`;

interface PipelineSchemaReviewModalProps {
  isOpen: boolean;
  pipeline: Pipeline;
  onClose: () => void;
}

const PipelineSchemaReviewModalContent: FC<PipelineSchemaReviewModalProps> = ({
  isOpen,
  pipeline,
  onClose,
}) => {
  const { toast } = useToast();
  const { changes, groups, error, isLoading, isFetching, refetch } =
    usePipelineSchemaChanges(pipeline);
  const check = usePipelineSchemaCheck(pipeline);
  const { decisions, alternativeIds, setApproved, setAlternative } =
    usePipelineSchemaDecisions(changes);
  const { tableDetails, columnSelectableResources } = usePipelineSchemaTableDetails(changes);
  const { save, isSaving } = usePipelineSchemaSave(pipeline);
  const editTable = usePipelineSchemaTableEdit();
  const hasUnsavedChanges = usePipelineHasUnsavedChanges();
  const connections = usePipelineCanvasConnections();
  const hasManySinks = new Set(groups.map((group) => group.toNode)).size > 1;

  const approvedIds = new Set(decisions.map(({ change }) => change.id));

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

  const canApprove = decisions.length > 0 && !hasUnsavedChanges && !isSaving;

  const handleKeyDownCapture = (event: KeyboardEvent<HTMLElement>) => {
    if (event.key !== "Enter" || !(event.metaKey || event.ctrlKey)) return;
    event.preventDefault();
    event.stopPropagation();
    if (canApprove) handleApprove();
  };

  const renderBody = () => {
    if (isLoading) return <PendingLayout />;
    if (error) {
      return (
        <ErrorLayout
          header="Failed to load schema changes"
          description="The changes waiting for review could not be loaded."
          detail={getErrorMessage(error, "Load failed")}
          actions={
            <Button
              label="Try again"
              variant={ButtonVariant.SECONDARY}
              isLoading={isFetching}
              onClick={() => void refetch()}
            />
          }
        />
      );
    }
    if (!changes.length && check.error) {
      return (
        <ErrorLayout
          header="Schema check failed"
          description="The source and the destination could not be compared."
          detail={getErrorMessage(check.error, "Check failed")}
          actions={
            <Button
              label="Try again"
              variant={ButtonVariant.SECONDARY}
              isLoading={check.isFetching}
              onClick={() => void check.refetch()}
            />
          }
        />
      );
    }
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
      <PipelineSchemaReviewModalList onKeyDownCapture={handleKeyDownCapture}>
        <Flex direction={FlexDirection.COLUMN} fillWidth>
          {groups.map((group, index) => (
            <PipelineSchemaReviewModalGroup
              key={group.id}
              group={group}
              sinkName={
                hasManySinks ? (connections.get(group.toNode)?.name ?? group.toNode) : undefined
              }
              hasDivider={index > 0}
              tableDetail={tableDetails.get(group.resource)}
              canExcludeColumns={columnSelectableResources.has(group.resource)}
              approvedIds={approvedIds}
              alternativeIds={alternativeIds}
              onApprovedChange={setApproved}
              onAlternativeChange={setAlternative}
              onEditTable={() => editTable(group)}
            />
          ))}
        </Flex>
      </PipelineSchemaReviewModalList>
    );
  };

  return (
    <Modal
      isOpen={isOpen}
      header={PIPELINE_SCHEMA_REVIEW_TITLE}
      size={ModalSize.LARGE}
      isFlush={changes.length > 0}
      hasDividers
      footer={
        <Flex justifyContent={JustifyContent.END} gap={8} fillWidth>
          <Button label="Cancel" variant={ButtonVariant.SECONDARY} onClick={onClose} />
          {changes.length > 0 && (
            <Button
              label={
                decisions.length === changes.length
                  ? "Approve all"
                  : `Approve ${decisions.length} of ${changes.length}`
              }
              hotKeys={["mod", "enter"]}
              shouldBindHotKey
              isDisabled={!decisions.length || hasUnsavedChanges}
              isLoading={isSaving}
              tooltip={hasUnsavedChanges ? PIPELINE_SCHEMA_UNSAVED_HINT : undefined}
              onClick={handleApprove}
            />
          )}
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
