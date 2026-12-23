import { create } from "@bufbuild/protobuf";

import { type ConnectorKind, EnumOptionSchema } from "@/gen/ingestion/v1/common_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import {
  ALCHEMY_CONNECTOR,
  ALCHEMY_FUNCTION_FIELD,
  ALCHEMY_PARAMETERS_FIELD,
  ALCHEMY_PRIMARY_KEY_FIELD,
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
import { PIPELINE_SCHEMA_POLICY_FIELD } from "@/pages/pipelines/components/schema/constants";

import { createGetAlchemyFunctionInput, useGetAlchemyFunctionQuery } from "@/api/queries/alchemy";
import { createGetConnectorInput, useGetConnectorQuery } from "@/api/queries/connectors";

export const usePipelineNodeConfig = (
  connection: Connection | undefined,
  kind: ConnectorKind,
  config: PipelineNodeConfig,
  defaultSchema?: string,
  hasSchemaRules = false,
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
  const savedKey = config[ALCHEMY_PRIMARY_KEY_FIELD];
  const keyColumns =
    connection?.connector === ALCHEMY_CONNECTOR
      ? [
          ...new Set([
            ...(functionData?.keyColumns ?? []),
            ...(Array.isArray(savedKey)
              ? savedKey.filter((key): key is string => typeof key === "string")
              : []),
          ]),
        ]
      : [];
  const keyOptions = keyColumns.map((value) => create(EnumOptionSchema, { value }));
  const connector = data?.connector;
  const allFields = connector?.configSchema?.fields ?? [];
  const scopedFields = getPipelineScopedFields(
    allFields.map((field) => {
      if (field.name === ALCHEMY_PARAMETERS_FIELD && parameterFields.length > 0) {
        return { ...field, fields: parameterFields };
      }
      if (field.name === ALCHEMY_PRIMARY_KEY_FIELD && keyOptions.length > 0) {
        return { ...field, enum: keyOptions };
      }
      return field;
    }),
  );
  const schemaDefaults =
    connector?.schemaField && defaultSchema
      ? { [connector.schemaField]: defaultSchema }
      : undefined;
  const values = { ...connection?.config, ...schemaDefaults, ...config };
  const displayValue = { ...getFieldDefaults(allFields, values), ...values };
  const fields = scopedFields.filter(
    (field) =>
      isFieldVisible(field, displayValue) &&
      !(hasSchemaRules && field.name === PIPELINE_SCHEMA_POLICY_FIELD),
  );
  return { scopedFields, fields, displayValue };
};
