import type { FC } from "react";
import { Fragment } from "react";

import Box from "@galaxy-io/dls/layout/Box";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import Grid, { GridAlignItems } from "@galaxy-io/dls/layout/Grid";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import Tooltip from "@galaxy-io/dls/tooltip/Tooltip";
import { EMPTY_VALUE, formatNumber } from "@galaxy-io/dls/utils/format";

import type { RunResourceState } from "@/gen/ingestion/v1/runs_pb";

import { PIPELINE_HISTORY_RUN_INFO_ALTERED_TOOLTIP_MIN_WIDTH } from "@/pages/pipelines/history/constants";

interface PipelineHistoryRunInfoAlteredColumnProps {
  resource: RunResourceState;
}

const PipelineHistoryRunInfoAlteredColumn: FC<PipelineHistoryRunInfoAlteredColumnProps> = ({
  resource,
}) => {
  if (resource.alteredValues === 0n) {
    return (
      <Text size={TextSize.BODY_SM} family={FontFamily.MONO} variant={TextVariant.TERTIARY}>
        {EMPTY_VALUE}
      </Text>
    );
  }

  return (
    <Tooltip
      body={
        <Box minWidth={PIPELINE_HISTORY_RUN_INFO_ALTERED_TOOLTIP_MIN_WIDTH}>
          <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={8} fillWidth>
            <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
              Values changed to fit the sink
            </Text>
            <Grid
              columns="minmax(0, 1fr) auto auto"
              gap={[4, 16]}
              alignItems={GridAlignItems.CENTER}
              fillWidth
            >
              {resource.conformed.map((entry) => (
                <Fragment key={`${entry.column}:${entry.rule}:${entry.action}`}>
                  <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
                    {entry.column}
                  </Text>
                  <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
                    {`${entry.rule} → ${entry.action}`}
                  </Text>
                  <Text
                    size={TextSize.BODY_SM}
                    family={FontFamily.MONO}
                    weight={TextWeight.MEDIUM}
                    align="right"
                  >
                    {formatNumber(entry.values)}
                  </Text>
                </Fragment>
              ))}
            </Grid>
          </Flex>
        </Box>
      }
    >
      <Flex>
        <Text size={TextSize.BODY_SM} family={FontFamily.MONO}>
          {formatNumber(resource.alteredValues)}
        </Text>
      </Flex>
    </Tooltip>
  );
};

export default PipelineHistoryRunInfoAlteredColumn;
