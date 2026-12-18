import type { FC } from "react";

import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";

import { ConnectorKind, ExecutionMode, ReplicationMode } from "@/gen/ingestion/v1/common_pb";

import { useCreatePipelineModalState } from "@/pages/pipelines/components/create/CreatePipelineModalProvider";
import CreatePipelineModalDeliveryConnection from "@/pages/pipelines/components/create/steps/components/CreatePipelineModalDeliveryConnection";
import CreatePipelineModalDeliveryFailure from "@/pages/pipelines/components/create/steps/components/CreatePipelineModalDeliveryFailure";
import CreatePipelineModalDeliveryNotifications from "@/pages/pipelines/components/create/steps/components/CreatePipelineModalDeliveryNotifications";
import CreatePipelineModalDeliverySchedule from "@/pages/pipelines/components/create/steps/components/CreatePipelineModalDeliverySchedule";
import CreatePipelineModalDeliveryWorker from "@/pages/pipelines/components/create/steps/components/CreatePipelineModalDeliveryWorker";

import { useNewPipelineAccess } from "@/api/queries/access";

const CreatePipelineModalDelivery: FC = () => {
  const { sourceConnection, sinks, executionMode, replication } = useCreatePipelineModalState();
  // A schedule needs invoke on every pipeline, and notifiers are added to the
  // pipeline once it exists, which needs update on it.
  const { canUpdate, canInvoke } = useNewPipelineAccess();

  return (
    <Flex alignItems={AlignItems.STRETCH} direction={FlexDirection.COLUMN} gap={12} fillWidth>
      {sourceConnection && (
        <CreatePipelineModalDeliveryConnection
          connection={sourceConnection}
          kind={ConnectorKind.SOURCE}
        />
      )}
      {sinks.map((sink) => (
        <CreatePipelineModalDeliveryConnection
          key={sink.connection.id}
          connection={sink.connection}
          kind={ConnectorKind.SINK}
          sink={sink}
        />
      ))}
      {executionMode !== ExecutionMode.CONTINUOUS && canInvoke !== false && (
        <CreatePipelineModalDeliverySchedule />
      )}
      {executionMode !== ExecutionMode.CONTINUOUS && replication !== ReplicationMode.CDC && (
        <CreatePipelineModalDeliveryFailure />
      )}
      {canUpdate !== false && <CreatePipelineModalDeliveryNotifications />}
      <CreatePipelineModalDeliveryWorker />
    </Flex>
  );
};

export default CreatePipelineModalDelivery;
