import type { FC } from "react";

import { CheckCircleIcon, CircleDashedIcon, CircleIcon } from "@phosphor-icons/react";
import { match } from "ts-pattern";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Icon, { IconVariant, IconWeight } from "@galaxy-io/dls/icons/Icon";
import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";

import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import ConnectorTile from "@/components/connections/ConnectorTile";

import {
  OBSERVABILITY_SETUP_STEP_TO_FLOW_MAP,
  OBSERVABILITY_SETUP_STEP_TO_ICON_MAP,
  OBSERVABILITY_SETUP_STEP_TO_LABEL_MAP,
} from "@/pages/observability/components/setup/constants";
import {
  ObservabilitySetupStep,
  type ObservabilitySetupStepState,
  ObservabilitySetupStepStatus,
} from "@/pages/observability/components/setup/types";

import { useFilamentFlowOpen, useFilamentSearchUpdate } from "@/module/hooks";
import type { FilamentFlowSeed, FilamentLayoutSearch } from "@/module/schemas";

import { useSuspenseConnectionAccess, useSuspensePipelineAccess } from "@/api/queries/access";

interface ObservabilitySetupStepButtonProps {
  state: ObservabilitySetupStepState;
}

const ObservabilitySetupStepButton: FC<ObservabilitySetupStepButtonProps> = ({ state }) => {
  const openFlow = useFilamentFlowOpen();
  const updateSearch = useFilamentSearchUpdate<FilamentLayoutSearch>();

  const canCreatePipeline = useSuspensePipelineAccess().canCreate !== false;
  const canCreateConnection = useSuspenseConnectionAccess().canCreate !== false;
  const canStart =
    state.step === ObservabilitySetupStep.PIPELINE ? canCreatePipeline : canCreateConnection;

  const label = OBSERVABILITY_SETUP_STEP_TO_LABEL_MAP[state.step];
  const icon = OBSERVABILITY_SETUP_STEP_TO_ICON_MAP[state.step];

  const handleOpenConnection = (connectionId: Connection["id"]) => {
    void updateSearch((prev) => ({ ...prev, connectionId }));
  };

  const handleOpenFlow = (seed: FilamentFlowSeed) => {
    openFlow(OBSERVABILITY_SETUP_STEP_TO_FLOW_MAP[state.step], seed);
  };

  return match(state)
    .with({ status: ObservabilitySetupStepStatus.COMPLETED }, ({ connection }) => (
      <Button
        label={connection.name}
        variant={ButtonVariant.SECONDARY}
        size={ButtonSize.X_LARGE}
        leading={
          <Flex alignItems={AlignItems.CENTER} gap={8}>
            <Icon
              component={CheckCircleIcon}
              weight={IconWeight.FILL}
              variant={IconVariant.SUCCESS}
            />
            <ConnectorTile connector={connection.connector} kind={connection.kind} />
          </Flex>
        }
        onClick={() => handleOpenConnection(connection.id)}
      />
    ))
    .with({ status: ObservabilitySetupStepStatus.ACTIVE }, ({ seed }) => (
      <Button
        label={label}
        variant={ButtonVariant.PRIMARY}
        size={ButtonSize.X_LARGE}
        icon={icon}
        leading={<Icon component={CircleIcon} variant={IconVariant.INHERIT} />}
        onClick={() => handleOpenFlow(seed)}
        isDisabled={!canStart}
      />
    ))
    .with({ status: ObservabilitySetupStepStatus.UPCOMING }, () => (
      <Button
        label={label}
        variant={ButtonVariant.SECONDARY}
        size={ButtonSize.X_LARGE}
        icon={icon}
        leading={<Icon component={CircleDashedIcon} variant={IconVariant.INHERIT} />}
        isDisabled
      />
    ))
    .exhaustive();
};

export default ObservabilitySetupStepButton;
