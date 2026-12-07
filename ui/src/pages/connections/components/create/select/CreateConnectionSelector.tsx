import { type FC, useCallback } from "react";

import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Modal from "@galaxy-io/dls/modal/Modal";

import type { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { ConnectorSpec } from "@/gen/ingestion/v1/connectors_pb";

import { CONNECTOR_KIND_TO_CREATE_TITLE_MAP } from "@/components/connections/constants";

import CreateConnectionSelectorBody from "@/pages/connections/components/create/select/CreateConnectionSelectorBody";
import { useCreateConnectionSelectorCatalog } from "@/pages/connections/components/create/select/hooks/useCreateConnectionSelectorCatalog";

import { useFilamentSearchUpdate } from "@/module/hooks";
import type { FilamentLayoutSearch } from "@/module/schemas";

interface CreateConnectionSelectorProps {
  isOpen: boolean;
  connectorKind: ConnectorKind;
  connectorSearch: string;
  onClose: () => void;
  onConnectorSelect: (connector: ConnectorSpec) => void;
}

const CreateConnectionSelector: FC<CreateConnectionSelectorProps> = ({
  isOpen,
  connectorKind,
  connectorSearch,
  onClose,
  onConnectorSelect,
}) => {
  const updateSearch = useFilamentSearchUpdate<FilamentLayoutSearch>();

  const { familyCount, searchedFamilies, error, isLoading } = useCreateConnectionSelectorCatalog(
    connectorKind,
    connectorSearch,
  );

  const handleSearch = useCallback(
    (search: string) => {
      void updateSearch((prev) => ({ ...prev, connectorSearch: search || undefined }), {
        replace: true,
      });
    },
    [updateSearch],
  );

  return (
    <Modal
      isOpen={isOpen}
      isFullscreen
      header={CONNECTOR_KIND_TO_CREATE_TITLE_MAP[connectorKind]}
      footer={<Button label="Cancel" variant={ButtonVariant.SECONDARY} onClick={onClose} />}
      hasDividers
      isFlush
      onOpenChange={(isOpen) => {
        if (!isOpen) onClose();
      }}
    >
      <CreateConnectionSelectorBody
        connectorKind={connectorKind}
        connectorSearch={connectorSearch}
        familyCount={familyCount}
        families={searchedFamilies}
        isLoading={isLoading}
        error={error}
        onSearch={handleSearch}
        onConnectorSelect={onConnectorSelect}
      />
    </Modal>
  );
};

export default CreateConnectionSelector;
