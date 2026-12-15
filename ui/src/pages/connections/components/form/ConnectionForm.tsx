import { type FC, useCallback, useMemo } from "react";

import { create, type JsonValue } from "@bufbuild/protobuf";
import { ArrowLeftIcon, CheckIcon } from "@phosphor-icons/react";
import { keepPreviousData } from "@tanstack/react-query";
import { match } from "ts-pattern";

import Beacon, { BeaconShape, BeaconVariant } from "@galaxy-io/dls/beacons/Beacon";
import Button, { ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Alert, { AlertVariant } from "@galaxy-io/dls/feedback/Alert";
import SelectInput from "@galaxy-io/dls/inputs/SelectInput";
import TextInput from "@galaxy-io/dls/inputs/TextInput";
import Box from "@galaxy-io/dls/layout/Box";
import ErrorLayout from "@galaxy-io/dls/layout/ErrorLayout";
import Flex, { AlignItems, FlexDirection, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import PendingLayout from "@galaxy-io/dls/layout/PendingLayout";
import { ToastVariant } from "@galaxy-io/dls/toast/Toast";
import { useToast } from "@galaxy-io/dls/toast/useToast";

import type { ConfigField, ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import { type ConnectorSpec, ValidateConfigRequestSchema } from "@/gen/ingestion/v1/connectors_pb";

import { ALCHEMY_CONNECTOR, ALCHEMY_FUNCTION_FIELD } from "@/components/alchemy/constants";
import { CONNECTOR_KIND_TO_NOUN_MAP } from "@/components/connections/constants";
import { formatConnectorName, getConnectorFamily } from "@/components/connections/utils";
import Field from "@/components/fields/Field";
import type { FieldComponent } from "@/components/fields/types";
import { getConnectionScopedFields, isFieldVisible } from "@/components/fields/utils";

import { getConnectorVersions } from "@/pages/connections/components/create/utils";
import ConnectionFormAlchemyFunction from "@/pages/connections/components/form/ConnectionFormAlchemyFunction";
import ConnectionFormHeader from "@/pages/connections/components/form/ConnectionFormHeader";
import ConnectionFormIngestionToggle from "@/pages/connections/components/form/ConnectionFormIngestionToggle";
import ConnectionFormPreviewAlert from "@/pages/connections/components/form/ConnectionFormPreviewAlert";
import {
  useConnectionFormActions,
  useConnectionFormState,
} from "@/pages/connections/components/form/ConnectionFormProvider";
import ConnectionFormWrapper from "@/pages/connections/components/form/ConnectionFormWrapper";
import {
  type ConnectionFormIngestion,
  ConnectionFormPhase,
  type ConnectionFormState,
} from "@/pages/connections/components/form/types";
import {
  getConnectionFormConfig,
  getConnectionFormIngestion,
  getUnplacedValidationErrors,
} from "@/pages/connections/components/form/utils";
import { createRequiredFieldsValidationErrorMap } from "@/pages/connections/components/form/validation";

import {
  createGetConnectorInput,
  useGetConnectorQuery,
  useListConnectorsQuery,
  useValidateConfigMutation,
} from "@/api/queries/connectors";

import { IS_DEBUG } from "@/constants";

import { getErrorMessage, isNotFoundError } from "@/utils/errors";
import { getNameError, isNameValid } from "@/utils/validation";

const CONNECTION_FORM_FIELD_TO_COMPONENT_MAP: Record<string, FieldComponent | undefined> = {
  [`${ALCHEMY_CONNECTOR}.${ALCHEMY_FUNCTION_FIELD}`]: ConnectionFormAlchemyFunction,
};

interface ConnectionFormProps {
  isOpen: boolean;
  connectorName: ConnectorSpec["name"];
  connectorKind: ConnectorKind;
  connectionId?: Connection["id"];
  secretRefs?: Connection["secretRefs"];
  onSubmit: (config: ConnectionFormState["config"]) => void;
  onClose: () => void;
  onBack?: () => void;
  onConnectorChange?: (connectorName: ConnectorSpec["name"]) => void;
}

const ConnectionForm: FC<ConnectionFormProps> = ({
  isOpen,
  connectorName,
  connectorKind,
  connectionId,
  secretRefs,
  onSubmit,
  onClose,
  onBack,
  onConnectorChange,
}) => {
  const state = useConnectionFormState();
  const {
    resetValidation,
    setConfigField,
    setName,
    setPhase,
    setShouldShowErrors,
    setValidationErrors,
  } = useConnectionFormActions();
  const { toast } = useToast();

  const { data, error, isError } = useGetConnectorQuery({
    input: createGetConnectorInput(connectorName, connectorKind),
    options: { retry: false, placeholderData: keepPreviousData },
  });
  const connector = data?.connector;
  const { data: catalogData } = useListConnectorsQuery({
    options: { enabled: !!onConnectorChange },
  });
  const catalog = catalogData?.connectors ?? [];
  const family = connector ? getConnectorFamily(connector, catalog) : undefined;
  const versions = family ? getConnectorVersions(family, catalog) : [];
  const versionOptions = versions.map((version) => ({
    id: version.name,
    label: `${version.apiVersion || version.version}${version.name === family?.aliasTarget ? " (default)" : ""}`,
  }));

  const submitLabel = connectionId ? "Save connection" : "Create connection";

  const { mutate: validateConfig } = useValidateConfigMutation();

  const fields = useMemo(
    () => getConnectionScopedFields(connector?.configSchema?.fields ?? []),
    [connector],
  );

  const config = useMemo(
    () => getConnectionFormConfig(fields, state.config),
    [fields, state.config],
  );

  const isDisabled =
    state.phase === ConnectionFormPhase.VALIDATING ||
    state.phase === ConnectionFormPhase.SUBMITTING;

  const nameError = useMemo(
    () => getNameError(state.name, state.shouldShowErrors),
    [state.name, state.shouldShowErrors],
  );

  const errorMap = useMemo(
    () => createRequiredFieldsValidationErrorMap(state.validationErrors),
    [state.validationErrors],
  );

  const getFieldError = useCallback(
    (fieldName: ConfigField["name"]): string | undefined =>
      state.shouldShowErrors ? errorMap.get(fieldName) : undefined,
    [state.shouldShowErrors, errorMap],
  );

  const handleTestConnection = useCallback(() => {
    setShouldShowErrors(true);
    if (!isNameValid(state.name)) {
      setPhase(ConnectionFormPhase.ERROR);
      return;
    }

    setPhase(ConnectionFormPhase.VALIDATING);
    setValidationErrors([]);

    validateConfig(
      create(ValidateConfigRequestSchema, {
        kind: connectorKind,
        connector: connectorName,
        config,
        connectionId: connectionId ?? "",
      }),
      {
        onSuccess: (response) => {
          if (response.valid) {
            setPhase(ConnectionFormPhase.VALIDATED);
          } else {
            setValidationErrors(response.errors);
            setPhase(ConnectionFormPhase.ERROR);
            toast({
              variant: ToastVariant.ERROR,
              header: "Validation failed",
              description: response.errors[0]?.message ?? "Connection could not be validated.",
            });
          }
        },
        onError: (error) => {
          setPhase(ConnectionFormPhase.ERROR);
          toast({
            variant: ToastVariant.ERROR,
            header: "Validation failed",
            description: getErrorMessage(error, "Validation failed"),
          });
        },
      },
    );
  }, [
    state.name,
    config,
    connectorName,
    connectorKind,
    connectionId,
    validateConfig,
    setPhase,
    setShouldShowErrors,
    setValidationErrors,
    toast,
  ]);

  const handleNameChange = useCallback((name: Connection["name"]) => setName(name), [setName]);

  const handleFieldChange = useCallback(
    (fieldName: ConfigField["name"], value: JsonValue) =>
      setConfigField({ field: fieldName, value }),
    [setConfigField],
  );

  const handleConnectorVersionChange = (version: string | null) => {
    if (!version || !onConnectorChange) return;
    resetValidation();
    onConnectorChange(version);
  };

  const handleSubmit = () => {
    onSubmit(config);
  };

  const getFieldValue = (fieldName: ConfigField["name"]): JsonValue => {
    return config[fieldName] ?? null;
  };

  const ingestionField = connector?.webhook?.ingestionField || undefined;
  const fieldValues = Object.fromEntries(fields.map((f) => [f.name, getFieldValue(f.name)]));
  const visibleFields = fields.filter(
    (field) => field.name !== ingestionField && isFieldVisible(field, fieldValues),
  );
  const unplacedErrors = state.shouldShowErrors
    ? getUnplacedValidationErrors(state.validationErrors, visibleFields)
    : [];

  const renderBody = () => {
    return (
      <>
        {ingestionField && (
          <ConnectionFormIngestionToggle
            value={getConnectionFormIngestion(getFieldValue(ingestionField))}
            isLocked={!!connectionId}
            isDisabled={isDisabled}
            onChange={(ingestion: ConnectionFormIngestion) =>
              handleFieldChange(ingestionField, ingestion)
            }
          />
        )}
        <TextInput
          value={state.name}
          onChange={handleNameChange}
          placeholder="Enter connection name..."
          label="Name"
          isRequired
          error={nameError}
          isDisabled={isDisabled}
          fillWidth
          autoFocus
        />
        {onConnectorChange && versionOptions.length > 1 && (
          <SelectInput
            label="API version"
            options={versionOptions}
            value={connector?.name ?? null}
            onChange={handleConnectorVersionChange}
            isDisabled={isDisabled}
            fillWidth
          />
        )}
        {visibleFields.map((field) => (
          <Field
            key={field.name}
            field={field}
            value={getFieldValue(field.name)}
            onChange={(value) => handleFieldChange(field.name, value)}
            getError={getFieldError}
            isDisabled={isDisabled}
            storedSecretRefs={secretRefs}
            component={CONNECTION_FORM_FIELD_TO_COMPONENT_MAP[`${connectorName}.${field.name}`]}
          />
        ))}
      </>
    );
  };

  const renderFooter = () => {
    return match(state.phase)
      .with(ConnectionFormPhase.IDLE, ConnectionFormPhase.ERROR, () => (
        <Button
          label="Validate"
          hotKeys={["mod", "enter"]}
          shouldBindHotKey
          onClick={handleTestConnection}
          isDisabled={isDisabled}
        />
      ))
      .with(ConnectionFormPhase.VALIDATING, () => (
        <Button label="Validate" hotKeys={["mod", "enter"]} isLoading />
      ))
      .with(ConnectionFormPhase.VALIDATED, () => (
        <Flex alignItems={AlignItems.CENTER} gap={16}>
          <Beacon shape={BeaconShape.SQUARE} variant={BeaconVariant.SUCCESS} label="Connected" />
          <Button
            label={submitLabel}
            icon={CheckIcon}
            hotKeys={["mod", "enter"]}
            shouldBindHotKey
            onClick={handleSubmit}
          />
        </Flex>
      ))
      .with(ConnectionFormPhase.SUBMITTING, () => (
        <Button label={submitLabel} hotKeys={["mod", "enter"]} isLoading />
      ))
      .exhaustive();
  };

  if (isError) {
    const isNotFound = isNotFoundError(error);
    const header = isNotFound ? "Connector not found" : "Failed to load connector";

    return (
      <ConnectionFormWrapper isOpen={isOpen} header={header} onClose={onClose}>
        <ErrorLayout
          header={header}
          description={
            isNotFound
              ? `No ${CONNECTOR_KIND_TO_NOUN_MAP[connectorKind]} connector named "${connectorName}" is available.`
              : "The connector could not be loaded. Try again later."
          }
          detail={IS_DEBUG ? error?.message : undefined}
          actions={
            <Button
              label={onBack ? "Choose a connector" : "Close"}
              onClick={onBack ?? onClose}
              variant={ButtonVariant.SECONDARY}
            />
          }
        />
      </ConnectionFormWrapper>
    );
  }

  if (!connector) {
    return (
      <ConnectionFormWrapper
        isOpen={isOpen}
        header={connectionId ? "Edit connection" : "New connection"}
        onClose={onClose}
      >
        <PendingLayout />
      </ConnectionFormWrapper>
    );
  }

  return (
    <ConnectionFormWrapper
      isOpen={isOpen}
      header={
        <ConnectionFormHeader
          connectorName={connectorName}
          connectorKind={connectorKind}
          title={`${connectionId ? "Edit" : "New"} ${formatConnectorName(connector)} connection`}
        />
      }
      footer={
        <Flex
          alignItems={AlignItems.CENTER}
          justifyContent={onBack ? JustifyContent.SPACE_BETWEEN : JustifyContent.END}
          fillWidth
        >
          {onBack && (
            <Button
              onClick={onBack}
              icon={ArrowLeftIcon}
              label="Back"
              variant={ButtonVariant.SECONDARY}
            />
          )}
          {renderFooter()}
        </Flex>
      }
      onClose={onClose}
    >
      <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={16} fillWidth>
        {connector.isPreview && (
          <ConnectionFormPreviewAlert
            connectorName={connectorName}
            connectorKind={connectorKind}
            connectorApiVersion={connector.apiVersion}
          />
        )}
        {unplacedErrors.map((error) => (
          <Box key={`${error.field}:${error.message}`} fillWidth>
            <Alert variant={AlertVariant.ERROR}>{error.message}</Alert>
          </Box>
        ))}
        {renderBody()}
      </Flex>
    </ConnectionFormWrapper>
  );
};

export default ConnectionForm;
