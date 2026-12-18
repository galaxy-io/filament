import type { FC } from "react";

import { MagnifyingGlassIcon, PlusIcon } from "@phosphor-icons/react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import EmptyLayout, { EmptyLayoutSize } from "@galaxy-io/dls/layout/EmptyLayout";
import ErrorLayout, { ErrorLayoutSize } from "@galaxy-io/dls/layout/ErrorLayout";
import Flex, { AlignItems, JustifyContent } from "@galaxy-io/dls/layout/Flex";

import type { ConnectorKind } from "@/gen/ingestion/v1/common_pb";

import {
  CONNECTOR_KIND_TO_CREATE_TITLE_MAP,
  CONNECTOR_KIND_TO_PLURAL_NOUN_MAP,
} from "@/components/connections/constants";

import { CREATE_PIPELINE_MODAL_CONNECTOR_KIND_TO_EMPTY_DESCRIPTION_MAP } from "@/pages/pipelines/components/create/constants";
import { useCreatePipelineModalCreateConnection } from "@/pages/pipelines/components/create/hooks/useCreatePipelineModalCreateConnection";

import { useConnectionAccess } from "@/api/queries/access";

import { IS_DEBUG } from "@/constants";

interface CreatePipelineModalConnectionsStateProps {
  connectorKind: ConnectorKind;
  isFiltered: boolean;
  error?: Error | null;
}

const CreatePipelineModalConnectionsState: FC<CreatePipelineModalConnectionsStateProps> = ({
  connectorKind,
  isFiltered,
  error,
}) => {
  const handleCreateConnection = useCreatePipelineModalCreateConnection(connectorKind);
  const { canCreate } = useConnectionAccess();

  const pluralNoun = CONNECTOR_KIND_TO_PLURAL_NOUN_MAP[connectorKind];

  const renderState = () => {
    if (error) {
      return (
        <ErrorLayout
          size={ErrorLayoutSize.SMALL}
          header={`Failed to load ${pluralNoun}`}
          detail={IS_DEBUG ? error.message : undefined}
        />
      );
    }

    if (isFiltered) {
      return (
        <EmptyLayout
          size={EmptyLayoutSize.SMALL}
          icon={MagnifyingGlassIcon}
          header={`No ${pluralNoun} match your search`}
          role="status"
        />
      );
    }

    return (
      <EmptyLayout
        size={EmptyLayoutSize.SMALL}
        header={`No ${pluralNoun} yet`}
        description={CREATE_PIPELINE_MODAL_CONNECTOR_KIND_TO_EMPTY_DESCRIPTION_MAP[connectorKind]}
        actions={
          canCreate !== false && (
            <Button
              label={CONNECTOR_KIND_TO_CREATE_TITLE_MAP[connectorKind]}
              icon={PlusIcon}
              variant={ButtonVariant.SECONDARY}
              onClick={handleCreateConnection}
            />
          )
        }
      />
    );
  };

  return (
    <Flex
      fillWidth
      height="100%"
      minHeight={240}
      alignItems={AlignItems.CENTER}
      justifyContent={JustifyContent.CENTER}
      padding={24}
    >
      {renderState()}
    </Flex>
  );
};

export default CreatePipelineModalConnectionsState;
