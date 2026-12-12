import type { FC } from "react";

import { styled } from "@linaria/react";
import { FlowArrowIcon } from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import { HAIRLINE_WIDTH } from "@galaxy-io/dls/styles/mixins";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import { ConnectorKind } from "@/gen/ingestion/v1/common_pb";

import ConnectorTile from "@/components/connections/ConnectorTile";
import { useConnectorFamilies } from "@/components/connections/hooks/useConnectorFamilies";
import EmptyGraphic from "@/components/EmptyGraphic";
import EmptyGraphicGhostBar from "@/components/EmptyGraphicGhostBar";
import EmptyGraphicGhostTile from "@/components/EmptyGraphicGhostTile";
import EmptyGraphicGhostTileFallback from "@/components/EmptyGraphicGhostTileFallback";

const PIPELINES_PAGE_EMPTY_GRAPHIC_ROW_HEIGHT = 44;

interface PipelinesEmptyRow {
  sinkCount: number;
  nameWidth: number;
  metaWidth: number;
}

const PIPELINES_EMPTY_ROWS: PipelinesEmptyRow[] = [
  { sinkCount: 2, nameWidth: 120, metaWidth: 60 },
  { sinkCount: 1, nameWidth: 90, metaWidth: 44 },
  { sinkCount: 3, nameWidth: 140, metaWidth: 70 },
  { sinkCount: 2, nameWidth: 104, metaWidth: 52 },
];

const PIPELINES_EMPTY_SINK_SLOTS = [0, 1, 2];

const PIPELINES_EMPTY_SINK_START_INDEXES = PIPELINES_EMPTY_ROWS.map((_, rowIndex) =>
  PIPELINES_EMPTY_ROWS.slice(0, rowIndex).reduce((total, row) => total + row.sinkCount, 0),
);

const GhostRow = styled.div`
  height: ${PIPELINES_PAGE_EMPTY_GRAPHIC_ROW_HEIGHT}px;

  display: flex;
  align-items: center;
  gap: ${t.space[12]};
  padding: 0 ${t.space[12]};

  background-color: ${t.color.background.primary};

  border: ${HAIRLINE_WIDTH} solid ${t.color.border.primary};
  border-radius: ${t.radius.lg};
`;

const PipelinesPageEmptyGraphic: FC = () => {
  const sourceSpecs = useConnectorFamilies(ConnectorKind.SOURCE);
  const sinkSpecs = useConnectorFamilies(ConnectorKind.SINK);

  return (
    <EmptyGraphic>
      <Flex direction={FlexDirection.COLUMN} gap={8}>
        {PIPELINES_EMPTY_ROWS.map((row, rowIndex) => {
          const sourceSpec = sourceSpecs[rowIndex];

          return (
            <GhostRow key={row.nameWidth}>
              <Flex alignItems={AlignItems.CENTER} gap={8}>
                {sourceSpec ? (
                  <EmptyGraphicGhostTile>
                    <ConnectorTile connector={sourceSpec.name} kind={sourceSpec.kind} />
                  </EmptyGraphicGhostTile>
                ) : (
                  <EmptyGraphicGhostTileFallback />
                )}
                <Icon component={FlowArrowIcon} variant={IconVariant.DISABLED} />
                <Flex alignItems={AlignItems.CENTER} gap={4}>
                  {PIPELINES_EMPTY_SINK_SLOTS.slice(0, row.sinkCount).map((slot) => {
                    const sinkSpec = sinkSpecs[PIPELINES_EMPTY_SINK_START_INDEXES[rowIndex] + slot];

                    return sinkSpec ? (
                      <EmptyGraphicGhostTile key={slot}>
                        <ConnectorTile connector={sinkSpec.name} kind={sinkSpec.kind} />
                      </EmptyGraphicGhostTile>
                    ) : (
                      <EmptyGraphicGhostTileFallback key={slot} />
                    );
                  })}
                </Flex>
              </Flex>
              <EmptyGraphicGhostBar $width={row.nameWidth} />
              <FlexItem grow={1} />
              <EmptyGraphicGhostBar $width={row.metaWidth} />
            </GhostRow>
          );
        })}
      </Flex>
    </EmptyGraphic>
  );
};

export default PipelinesPageEmptyGraphic;
