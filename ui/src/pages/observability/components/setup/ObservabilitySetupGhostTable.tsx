import type { FC } from "react";

import { styled } from "@linaria/react";
import { FlowArrowIcon } from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Box, { BoxVariant } from "@galaxy-io/dls/layout/Box";
import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import Widget from "@galaxy-io/dls/widget/Widget";

import EmptyGraphicGhostBar from "@/components/EmptyGraphicGhostBar";
import EmptyGraphicGhostTileFallback from "@/components/EmptyGraphicGhostTileFallback";
import EmptyGraphicVeil, { EmptyGraphicVeilFade } from "@/components/EmptyGraphicVeil";

import {
  OBSERVABILITY_PIPELINES_BAR_GAP,
  OBSERVABILITY_PIPELINES_BAR_HEIGHT,
  OBSERVABILITY_PIPELINES_BAR_WIDTH,
  OBSERVABILITY_PIPELINES_HEADER_HEIGHT,
  OBSERVABILITY_PIPELINES_ROW_HEIGHT,
} from "@/pages/observability/components/pipelines/constants";
import ObservabilityPipelinesFrame from "@/pages/observability/components/pipelines/ObservabilityPipelinesFrame";
import ObservabilityPipelinesGrid from "@/pages/observability/components/pipelines/ObservabilityPipelinesGrid";
import { ObservabilityPipelinesColumn } from "@/pages/observability/components/pipelines/types";
import { getObservabilityPipelinesTrackWidth } from "@/pages/observability/components/pipelines/utils";
import {
  OBSERVABILITY_SETUP_GHOST_TABLE_COLUMN_TO_HEADER_WIDTH_MAP,
  OBSERVABILITY_SETUP_GHOST_TABLE_RECORDS_WIDTH,
  OBSERVABILITY_SETUP_GHOST_TABLE_ROWS,
  OBSERVABILITY_SETUP_GHOST_TABLE_SINK_SLOTS,
  OBSERVABILITY_SETUP_GHOST_TABLE_TITLE_WIDTH,
} from "@/pages/observability/components/setup/constants";
import ObservabilitySetupGhostTableCell from "@/pages/observability/components/setup/ObservabilitySetupGhostTableCell";
import { getObservabilityBucketCount } from "@/pages/observability/utils";

import { useObservabilitySearch } from "@/module/hooks";

const GhostTableVeil = styled(EmptyGraphicVeil)`
  height: 100%;
  overflow: hidden;
`;

const GhostTableHeader = styled(ObservabilityPipelinesGrid)`
  height: ${OBSERVABILITY_PIPELINES_HEADER_HEIGHT}px;
`;

const GhostTableRow = styled(ObservabilityPipelinesGrid)`
  height: ${OBSERVABILITY_PIPELINES_ROW_HEIGHT}px;
`;

const ObservabilitySetupGhostTable: FC = () => {
  const { timeframe } = useObservabilitySearch();
  const bucketCount = getObservabilityBucketCount(timeframe);
  const buckets = Array.from({ length: bucketCount }, (_, bucket) => bucket);

  return (
    <GhostTableVeil fade={EmptyGraphicVeilFade.BOTTOM} aria-hidden>
      <Widget
        isFlush
        gap={0}
        header={<EmptyGraphicGhostBar $width={OBSERVABILITY_SETUP_GHOST_TABLE_TITLE_WIDTH} />}
      >
        <ObservabilityPipelinesFrame $trackWidth={getObservabilityPipelinesTrackWidth(bucketCount)}>
          <GhostTableHeader>
            {Object.values(ObservabilityPipelinesColumn).map((column) => (
              <ObservabilitySetupGhostTableCell key={column} column={column}>
                <EmptyGraphicGhostBar
                  $width={OBSERVABILITY_SETUP_GHOST_TABLE_COLUMN_TO_HEADER_WIDTH_MAP[column]}
                />
              </ObservabilitySetupGhostTableCell>
            ))}
          </GhostTableHeader>
          {OBSERVABILITY_SETUP_GHOST_TABLE_ROWS.map((row) => (
            <GhostTableRow key={row.nameWidth}>
              <ObservabilitySetupGhostTableCell column={ObservabilityPipelinesColumn.FLOW}>
                <Flex alignItems={AlignItems.CENTER} gap={8}>
                  <EmptyGraphicGhostTileFallback />
                  <Icon component={FlowArrowIcon} variant={IconVariant.DISABLED} />
                  <Flex alignItems={AlignItems.CENTER} gap={4}>
                    {OBSERVABILITY_SETUP_GHOST_TABLE_SINK_SLOTS.slice(0, row.sinkCount).map(
                      (slot) => (
                        <EmptyGraphicGhostTileFallback key={slot} />
                      ),
                    )}
                  </Flex>
                </Flex>
              </ObservabilitySetupGhostTableCell>
              <ObservabilitySetupGhostTableCell column={ObservabilityPipelinesColumn.PIPELINE}>
                <EmptyGraphicGhostBar $width={row.nameWidth} />
              </ObservabilitySetupGhostTableCell>
              <ObservabilitySetupGhostTableCell column={ObservabilityPipelinesColumn.RUNS}>
                <Flex gap={OBSERVABILITY_PIPELINES_BAR_GAP}>
                  {buckets.map((bucket) => (
                    <Box
                      key={bucket}
                      width={OBSERVABILITY_PIPELINES_BAR_WIDTH}
                      height={OBSERVABILITY_PIPELINES_BAR_HEIGHT}
                      variant={BoxVariant.SECONDARY}
                    />
                  ))}
                </Flex>
              </ObservabilitySetupGhostTableCell>
              <ObservabilitySetupGhostTableCell column={ObservabilityPipelinesColumn.LAST_RUN}>
                <EmptyGraphicGhostBar $width={row.lastRunWidth} />
              </ObservabilitySetupGhostTableCell>
              <ObservabilitySetupGhostTableCell column={ObservabilityPipelinesColumn.RECORDS}>
                <EmptyGraphicGhostBar $width={OBSERVABILITY_SETUP_GHOST_TABLE_RECORDS_WIDTH} />
              </ObservabilitySetupGhostTableCell>
            </GhostTableRow>
          ))}
        </ObservabilityPipelinesFrame>
      </Widget>
    </GhostTableVeil>
  );
};

export default ObservabilitySetupGhostTable;
