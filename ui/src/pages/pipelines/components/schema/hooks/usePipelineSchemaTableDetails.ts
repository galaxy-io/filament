import { useMemo } from "react";

import { create } from "@bufbuild/protobuf";
import pluralize from "pluralize";

import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";

import {
  GetResourceColumnsRequestSchema,
  type ResourceColumns,
} from "@/gen/ingestion/v1/connectors_pb";

import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import {
  type PipelineSchemaChange,
  PipelineSchemaChangeKind,
} from "@/pages/pipelines/components/schema/types";

import { useGetResourceColumnsQuery } from "@/api/queries/connectors";
import { PROBE_QUERY_OPTIONS } from "@/api/queries/constants";

export const usePipelineSchemaTableDetails = (changes: PipelineSchemaChange[]) => {
  const connections = usePipelineCanvasConnections();
  const tables = useMemo(
    () => changes.filter((change) => change.kind === PipelineSchemaChangeKind.TABLE_ADDED),
    [changes],
  );
  const connectionId = connections.get(tables[0]?.fromNode ?? "")?.id ?? "";

  const { data } = useGetResourceColumnsQuery({
    input: create(GetResourceColumnsRequestSchema, {
      connectionId,
      resources: [...new Set(tables.map((change) => change.resource))],
    }),
    options: { ...PROBE_QUERY_OPTIONS, enabled: connectionId !== "" },
  });

  return useMemo(
    () =>
      new Map<ResourceColumns["resource"], string>(
        (data?.resources ?? []).map(({ resource, columns }) => [
          resource,
          columns.length ? pluralize("column", columns.length, true) : EMPTY_VALUE,
        ]),
      ),
    [data?.resources],
  );
};
