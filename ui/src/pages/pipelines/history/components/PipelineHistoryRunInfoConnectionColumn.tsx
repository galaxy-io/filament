import type { FC } from "react";

import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize } from "@galaxy-io/dls/text/Text";
import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";

import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { RunResourceState } from "@/gen/ingestion/v1/runs_pb";

import ConnectorTile from "@/components/connections/ConnectorTile";
import { ConnectorTileSize } from "@/components/connections/types";

import PipelineHistoryRunInfoResourcePath from "@/pages/pipelines/history/components/PipelineHistoryRunInfoResourcePath";

import { useFilamentSearchUpdate } from "@/module/hooks";
import type { FilamentLayoutSearch } from "@/module/schemas";

import { createGetConnectionInput, useGetConnectionQuery } from "@/api/queries/connections";

interface PipelineHistoryRunInfoConnectionColumnProps {
  connectionId: Connection["id"];
  resourceName?: RunResourceState["resourceName"];
}

const PipelineHistoryRunInfoConnectionColumn: FC<PipelineHistoryRunInfoConnectionColumnProps> = ({
  connectionId,
  resourceName,
}) => {
  const updateSearch = useFilamentSearchUpdate<FilamentLayoutSearch>();

  const { data: connectionData } = useGetConnectionQuery({
    input: createGetConnectionInput(connectionId),
    options: { enabled: !!connectionId },
  });

  const connectionName = connectionData?.connection?.name ?? EMPTY_VALUE;

  const handleConnectorTileClick = (e: React.MouseEvent) => {
    e.preventDefault();
    e.stopPropagation();
    if (connectionData?.connection) {
      void updateSearch((prev) => ({
        ...prev,
        connectionId: connectionData?.connection?.id,
      }));
    }
  };

  const renderContent = () => {
    return (
      <Flex alignItems={AlignItems.CENTER} gap={8} fillWidth>
        <FlexItem shrink={0}>
          <ConnectorTile
            connector={connectionData?.connection?.connector ?? ""}
            kind={connectionData?.connection?.kind}
            size={ConnectorTileSize.SMALL}
            onClick={handleConnectorTileClick}
          />
        </FlexItem>
        {resourceName ? (
          <PipelineHistoryRunInfoResourcePath
            connectionName={connectionName}
            resourceName={resourceName}
          />
        ) : (
          <FlexItem minWidth={0}>
            <Text size={TextSize.BODY_SM} lineClamp={1} shouldTooltipOnOverflow>
              {connectionName}
            </Text>
          </FlexItem>
        )}
      </Flex>
    );
  };

  return renderContent();
};

export default PipelineHistoryRunInfoConnectionColumn;
