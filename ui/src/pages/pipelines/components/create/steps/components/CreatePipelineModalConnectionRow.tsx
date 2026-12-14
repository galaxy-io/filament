import type { FC } from "react";

import { styled } from "@linaria/react";

import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";
import RadioInput from "@galaxy-io/dls/inputs/RadioInput";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextVariant } from "@galaxy-io/dls/text/Text";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import { IngestionService } from "@/gen/ingestion/v1/service_pb";

import ConnectorTile from "@/components/connections/ConnectorTile";
import { useConnectionWebhookSpec } from "@/components/webhooks/hooks/useConnectionWebhookSpec";
import { getWebhookConnectorTileBadge } from "@/components/webhooks/utils";

import {
  useCreatePipelineModalActions,
  useCreatePipelineModalState,
} from "@/pages/pipelines/components/create/CreatePipelineModalProvider";
import CreatePipelineModalConnectionRowFrame from "@/pages/pipelines/components/create/steps/components/CreatePipelineModalConnectionRowFrame";
import { isCreatePipelineModalConnectionSelectable } from "@/pages/pipelines/components/create/utils";

import { call, useCallsAllowed, useNewPipelineAccess } from "@/api/queries/access";

const RowControlWrapper = styled.div`
  display: flex;
  align-items: center;
  flex-shrink: 0;
  pointer-events: none;
`;

interface CreatePipelineModalConnectionRowProps {
  connection: Connection;
  kind: ConnectorKind;
}

const CreatePipelineModalConnectionRow: FC<CreatePipelineModalConnectionRowProps> = ({
  connection,
  kind,
}) => {
  const { sourceConnection, sinkConnections, executionMode } = useCreatePipelineModalState();
  const { selectSource, toggleSink } = useCreatePipelineModalActions();
  const { webhook } = useConnectionWebhookSpec(connection);

  const isSource = kind === ConnectorKind.SOURCE;
  // A webhook source's endpoint is bound to the new pipeline, which updates
  // the connection and the pipeline.
  const isWebhookSource = isSource && !!webhook;
  const canUpdateConnection = useCallsAllowed(
    isWebhookSource
      ? [call(IngestionService.method.updateConnection, { connection: { id: connection.id } })]
      : [],
  )?.[0];
  const { canUpdate: canUpdateNewPipeline } = useNewPipelineAccess();
  const cannotRouteWebhook =
    isWebhookSource && (canUpdateConnection === false || canUpdateNewPipeline === false);
  const isDisabled =
    !isCreatePipelineModalConnectionSelectable(connection, executionMode) || cannotRouteWebhook;

  const handleClick = () => {
    if (isSource) {
      selectSource(connection);
      return;
    }
    toggleSink(connection);
  };

  return (
    <CreatePipelineModalConnectionRowFrame
      $isDisabled={isDisabled}
      onClick={isDisabled ? undefined : handleClick}
    >
      <RowControlWrapper onClick={(event) => event.stopPropagation()}>
        {isSource ? (
          <RadioInput
            name="create-pipeline-source"
            isSelected={sourceConnection?.id === connection.id}
            isDisabled={isDisabled}
            onChange={() => selectSource(connection)}
            ariaLabel={connection.name}
          />
        ) : (
          <CheckboxInput
            isChecked={sinkConnections.some((sink) => sink.id === connection.id)}
            isDisabled={isDisabled}
            onChange={() => toggleSink(connection)}
            ariaLabel={connection.name}
          />
        )}
      </RowControlWrapper>
      <ConnectorTile
        connector={connection.connector}
        kind={connection.kind}
        badge={getWebhookConnectorTileBadge(webhook)}
      />
      <FlexItem minWidth={0} overflow="hidden">
        <Text lineClamp={1} variant={isDisabled ? TextVariant.DISABLED : TextVariant.PRIMARY}>
          {connection.name}
        </Text>
      </FlexItem>
    </CreatePipelineModalConnectionRowFrame>
  );
};

export default CreatePipelineModalConnectionRow;
