import type { FC } from "react";

import { create } from "@bufbuild/protobuf";
import { KeyIcon } from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import { GetResourceColumnsRequestSchema } from "@/gen/ingestion/v1/connectors_pb";

import { usePipelineCanvasConnections } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasConnections";
import type { ReviewRow } from "@/pages/pipelines/schema/useSchemaReviews";

import { useGetResourceColumnsQuery } from "@/api/queries/connectors";
import { PROBE_QUERY_OPTIONS } from "@/api/queries/constants";

const PipelineSchemaNewTable: FC<{ row: ReviewRow }> = ({ row }) => {
  const connections = usePipelineCanvasConnections();
  const connectionId = connections.get(row.edge.source)?.id;
  const { data, isLoading } = useGetResourceColumnsQuery({
    input: create(GetResourceColumnsRequestSchema, { connectionId, resources: [row.resource] }),
    options: { ...PROBE_QUERY_OPTIONS, enabled: !!connectionId },
  });
  const columns = data?.resources.find((r) => r.resource === row.resource)?.columns ?? [];
  return (
    <Flex direction={FlexDirection.COLUMN} fillWidth>
      <Divider />
      <Flex direction={FlexDirection.COLUMN} alignItems={AlignItems.START} padding={16} gap={8}>
        <Text>New source table</Text>
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          {row.pending ? "Approve this table" : "Configure this table"} to add it to the draft. Save
          to include it in the next run.
        </Text>
      </Flex>
      <Flex padding={[8, 16]}>
        <Text variant={TextVariant.SECONDARY} size={TextSize.BODY_SM}>
          {isLoading
            ? "Loading source columns…"
            : columns.length
              ? `Source columns (${columns.length})`
              : "Source columns unavailable"}
        </Text>
      </Flex>
      {columns.map((c) => (
        <Flex direction={FlexDirection.COLUMN} key={c.name} fillWidth>
          <Divider />
          <Flex alignItems={AlignItems.CENTER} gap={8} padding={[12, 16]} fillWidth>
            <Text family={FontFamily.MONO}>{c.name}</Text>
            {c.isPrimaryKey && (
              <Icon
                component={KeyIcon}
                size={12}
                tooltip="Primary key"
                variant={IconVariant.TERTIARY}
              />
            )}
            <FlexItem grow={1} />
            <Text family={FontFamily.MONO} variant={TextVariant.SECONDARY}>
              {c.nativeType || c.logicalType}
            </Text>
          </Flex>
        </Flex>
      ))}
    </Flex>
  );
};
export default PipelineSchemaNewTable;
