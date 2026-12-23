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

const PROBED_KINDS = [PipelineSchemaChangeKind.TABLE_ADDED, PipelineSchemaChangeKind.COLUMN_ADDED];

export const usePipelineSchemaTableDetails = (changes: PipelineSchemaChange[]) => {
  const connections = usePipelineCanvasConnections();
  const probed = useMemo(
    () => changes.filter((change) => PROBED_KINDS.includes(change.kind)),
    [changes],
  );
  const connectionId = connections.get(probed[0]?.fromNode ?? "")?.id ?? "";

  const { data } = useGetResourceColumnsQuery({
    input: create(GetResourceColumnsRequestSchema, {
      connectionId,
      resources: [...new Set(probed.map((change) => change.resource))],
    }),
    options: { ...PROBE_QUERY_OPTIONS, enabled: connectionId !== "" },
  });

  return useMemo(() => {
    const resources = data?.resources ?? [];
    return {
      tableDetails: new Map<ResourceColumns["resource"], string>(
        resources.map(({ resource, columns }) => [
          resource,
          columns.length ? pluralize("column", columns.length, true) : EMPTY_VALUE,
        ]),
      ),
      columnSelectableResources: new Set<ResourceColumns["resource"]>(
        resources
          .filter(({ selectableColumns }) => selectableColumns)
          .map(({ resource }) => resource),
      ),
    };
  }, [data?.resources]);
};
