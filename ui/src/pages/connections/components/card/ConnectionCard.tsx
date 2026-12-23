import type { FC } from "react";

import { FlowArrowIcon } from "@phosphor-icons/react";
import pluralize from "pluralize";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Flex, { AlignItems, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { EMPTY_VALUE } from "@galaxy-io/dls/utils/format";
import Widget from "@galaxy-io/dls/widget/Widget";

import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import ConnectionKindChip from "@/components/connections/ConnectionKindChip";
import ConnectorTile from "@/components/connections/ConnectorTile";
import { useConnectionWebhookSpec } from "@/components/webhooks/hooks/useConnectionWebhookSpec";
import { getWebhookConnectorTileBadge } from "@/components/webhooks/utils";

import { formatVersion } from "@/utils/format";

interface ConnectionCardProps {
  connection: Connection;
  pipelineCount: number | undefined;
  onClick: () => void;
}

const ConnectionCard: FC<ConnectionCardProps> = ({ connection, pipelineCount, onClick }) => {
  const { webhook } = useConnectionWebhookSpec(connection);
  const pipelineLabel =
    pipelineCount === undefined ? EMPTY_VALUE : pluralize("pipeline", pipelineCount, true);

  return (
    <Widget
      isInteractive
      onClick={onClick}
      ariaLabel={connection.name}
      footer={
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          {formatVersion(connection.version)}
        </Text>
      }
    >
      <Flex alignItems={AlignItems.START} fillWidth justifyContent={JustifyContent.SPACE_BETWEEN}>
        <Flex alignItems={AlignItems.CENTER} gap={8}>
          <FlexItem shrink={0}>
            <ConnectorTile
              connector={connection.connector}
              kind={connection.kind}
              badge={getWebhookConnectorTileBadge(webhook)}
            />
          </FlexItem>
          <Text size={TextSize.BODY_LG} weight={TextWeight.MEDIUM}>
            {connection.name}
          </Text>
        </Flex>
        <ConnectionKindChip kind={connection.kind} size={ChipSize.SMALL} />
      </Flex>
      <Flex alignItems={AlignItems.START}>
        <FlexItem shrink={0}>
          <Chip icon={FlowArrowIcon} label={pipelineLabel} variant={ChipVariant.SECONDARY} />
        </FlexItem>
      </Flex>
    </Widget>
  );
};

export default ConnectionCard;
