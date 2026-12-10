import type { ConnectorKind } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import {
  ALCHEMY_CONNECTOR,
  ALCHEMY_FUNCTION_FIELD,
  ALCHEMY_PARAMETERS_FIELD,
} from "@/components/alchemy/constants";
import {
  getFieldDefaults,
  getPipelineScopedFields,
  isFieldVisible,
} from "@/components/fields/utils";

import type {
  PipelineNodeConfig,
  PipelineNodeConfigState,
} from "@/pages/pipelines/components/node/types";

import { createGetAlchemyFunctionInput, useGetAlchemyFunctionQuery } from "@/api/queries/alchemy";
import { createGetConnectorInput, useGetConnectorQuery } from "@/api/queries/connectors";

export const usePipelineNodeConfig = (
  connection: Connection | undefined,
  kind: ConnectorKind,
  config: PipelineNodeConfig,
  defaultSchema?: string,
): PipelineNodeConfigState => {
  const { data } = useGetConnectorQuery({
    input: createGetConnectorInput(connection?.connector ?? "", kind),
    options: { enabled: !!connection?.connector },
  });
  const functionId =
    connection?.connector === ALCHEMY_CONNECTOR ? connection.config?.[ALCHEMY_FUNCTION_FIELD] : "";
  const { data: functionData } = useGetAlchemyFunctionQuery({
    input: createGetAlchemyFunctionInput(typeof functionId === "string" ? functionId : ""),
    options: { enabled: typeof functionId === "string" && functionId !== "" },
  });
  const parameterFields = functionData?.input ?? [];
  const connector = data?.connector;
  const allFields = connector?.configSchema?.fields ?? [];
  const scopedFields = getPipelineScopedFields(allFields).map((field) =>
    field.name === ALCHEMY_PARAMETERS_FIELD && parameterFields.length > 0
      ? { ...field, fields: parameterFields }
      : field,
  );
  const schemaDefaults =
    connector?.schemaField && defaultSchema
      ? { [connector.schemaField]: defaultSchema }
      : undefined;
  const values = { ...connection?.config, ...schemaDefaults, ...config };
  const displayValue = { ...getFieldDefaults(allFields, values), ...values };
  const fields = scopedFields.filter((field) => isFieldVisible(field, displayValue));
  return { scopedFields, fields, displayValue };
};
