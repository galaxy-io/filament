import type { FC } from "react";

import { ArrowLeftIcon, PlusIcon, WarningIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Flex, { AlignItems, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import BulletedList, { BulletedListSize } from "@galaxy-io/dls/lists/BulletedList";
import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";

import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";

import { useConnectionWebhookSpec } from "@/components/webhooks/hooks/useConnectionWebhookSpec";
import { useWebhookEndpointSync } from "@/components/webhooks/hooks/useWebhookEndpointSync";
import { getWebhookSourceRouteKeys } from "@/components/webhooks/utils";

import {
  useCreatePipelineModalActions,
  useCreatePipelineModalState,
} from "@/pages/pipelines/components/create/CreatePipelineModalProvider";
import {
  mapCreatePipelineNotifierToRequest,
  mapCreatePipelineStateToRequest,
} from "@/pages/pipelines/components/create/serialize";
import type { PipelineNotifier } from "@/pages/pipelines/components/notifier/types";

import { useFilamentNavigate } from "@/module/hooks";
import { FilamentPath } from "@/module/paths";

import { useCanBindWebhook, useNewPipelineAccess } from "@/api/queries/access";
import { useCreatePipelineNotifierMutation } from "@/api/queries/notifiers";
import { useCreatePipelineMutation } from "@/api/queries/pipelines";

import { getErrorMessage } from "@/utils/errors";

const WEBHOOK_BINDING_HINT =
  "Routing this source's webhooks needs update on the connection and on new pipelines";

const CreatePipelineModalFooter: FC = () => {
  const navigate = useFilamentNavigate();
  const { toast } = useToast();

  const state = useCreatePipelineModalState();
  const { goBack, goNext, setSubmitting } = useCreatePipelineModalActions();

  const { mutate: createPipeline } = useCreatePipelineMutation();
  const { mutateAsync: createPipelineNotifier } = useCreatePipelineNotifierMutation();
  const syncWebhookEndpoint = useWebhookEndpointSync();
  const { webhook } = useConnectionWebhookSpec(state.sourceConnection);
  const canBindWebhook = useCanBindWebhook(state.sourceConnection?.id);
  // A schedule needs invoke on every pipeline, and notifiers are added to the
  // new pipeline, so each is sent only when allowed.
  const { canUpdate: canAddNotifiers, canInvoke: canSchedule } = useNewPipelineAccess();

  const { isBackVisible, isLastStep, isNextDisabled, isSubmitting } = state;
  // Routing the source's webhook resources binds its endpoint to the new
  // pipeline, which the binding check must allow.
  const routesWebhook =
    isLastStep &&
    !!webhook &&
    !!state.sourceConnection &&
    getWebhookSourceRouteKeys(
      mapCreatePipelineStateToRequest(state, state.effectiveName, webhook).graph,
      state.sourceConnection.id,
      webhook,
    ).length > 0;
  const cannotBindWebhook = routesWebhook && canBindWebhook === false;
  const hints = cannotBindWebhook ? [...state.hints, WEBHOOK_BINDING_HINT] : state.hints;

  const handleNavigateToCanvas = (pipelineId: Pipeline["id"]) => {
    void navigate({ to: FilamentPath.PIPELINE_CANVAS, params: { id: pipelineId } });
  };

  const handleFinish = async (pipelineId: Pipeline["id"], notifiers: PipelineNotifier[]) => {
    for (const notifier of notifiers) {
      try {
        await createPipelineNotifier(mapCreatePipelineNotifierToRequest(notifier, pipelineId));
      } catch (error) {
        toast({
          variant: ToastVariant.ERROR,
          header: "Pipeline created without all notifiers",
          description: getErrorMessage(error, `Failed to add notifier ${notifier.name}`),
        });
        break;
      }
    }
    handleNavigateToCanvas(pipelineId);
  };

  const handleCreate = () => {
    setSubmitting(true);

    const request = mapCreatePipelineStateToRequest(state, state.effectiveName, webhook);
    if (canSchedule === false) {
      request.schedule = undefined;
    }
    createPipeline(request, {
      onSuccess: async (response) => {
        const pipelineId = response.pipeline?.id;
        if (!pipelineId) {
          setSubmitting(false);
          return;
        }
        toast({
          variant: ToastVariant.SUCCESS,
          header: "Pipeline created",
        });
        await syncWebhookEndpoint({
          sourceConnection: state.sourceConnection,
          pipelineId,
        });
        void handleFinish(pipelineId, canAddNotifiers === false ? [] : state.notifiers);
      },
      onError: (error) => {
        setSubmitting(false);
        toast({
          variant: ToastVariant.ERROR,
          header: "Create failed",
          description: getErrorMessage(error, "Failed to create pipeline"),
        });
      },
    });
  };

  const renderAction = () => {
    if (isLastStep) {
      return (
        <Button
          label={isSubmitting ? "Creating..." : "Create pipeline"}
          icon={PlusIcon}
          hotKeys={["mod", "enter"]}
          shouldBindHotKey
          isLoading={isSubmitting}
          isDisabled={isSubmitting || isNextDisabled || cannotBindWebhook}
          onClick={handleCreate}
        />
      );
    }

    return (
      <Button
        label="Next"
        hotKeys={["mod", "enter"]}
        shouldBindHotKey
        onClick={() => goNext()}
        isDisabled={isNextDisabled}
      />
    );
  };

  return (
    <Flex alignItems={AlignItems.CENTER} justifyContent={JustifyContent.SPACE_BETWEEN} fillWidth>
      <Button
        label="Back"
        icon={ArrowLeftIcon}
        variant={ButtonVariant.SECONDARY}
        onClick={() => goBack()}
        isDisabled={isSubmitting || !isBackVisible}
      />
      <Flex alignItems={AlignItems.CENTER} gap={12} grow={0} shrink={0}>
        {hints.length > 0 && (
          <Chip
            label="Invalid"
            icon={WarningIcon}
            variant={ChipVariant.ERROR}
            size={ChipSize.LARGE}
            tooltip={<BulletedList items={hints} size={BulletedListSize.SMALL} />}
          />
        )}
        {renderAction()}
      </Flex>
    </Flex>
  );
};

export default CreatePipelineModalFooter;
