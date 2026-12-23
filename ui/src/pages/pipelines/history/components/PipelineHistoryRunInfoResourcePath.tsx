import type { FC } from "react";

import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Flex, {
  AlignItems,
  FlexDirection,
  FlexWrap,
  JustifyContent,
} from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";
import Tooltip from "@galaxy-io/dls/tooltip/Tooltip";

import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { RunResourceState } from "@/gen/ingestion/v1/runs_pb";

import {
  PIPELINE_HISTORY_RUN_INFO_RESOURCE_PATH_HEIGHT,
  PIPELINE_HISTORY_RUN_INFO_RESOURCE_PATH_LABEL_MIN_WIDTH,
} from "@/pages/pipelines/history/constants";
import { splitPipelineHistoryConnectionName } from "@/pages/pipelines/history/utils";

interface PipelineHistoryRunInfoResourcePathProps {
  connectionName: Connection["name"];
  resourceName: RunResourceState["resourceName"];
}

const PipelineHistoryRunInfoResourcePath: FC<PipelineHistoryRunInfoResourcePathProps> = ({
  connectionName,
  resourceName,
}) => {
  const { tag, label } = splitPipelineHistoryConnectionName(connectionName);

  return (
    <Tooltip body={`${connectionName} / ${resourceName}`}>
      <Flex
        direction={FlexDirection.ROW_REVERSE}
        wrap={FlexWrap.WRAP}
        justifyContent={JustifyContent.START}
        alignItems={AlignItems.CENTER}
        gap={8}
        grow={1}
        minWidth={0}
        height={PIPELINE_HISTORY_RUN_INFO_RESOURCE_PATH_HEIGHT}
        overflow="hidden"
      >
        <FlexItem minWidth={0} maxWidth="100%">
          <Text
            size={TextSize.BODY_SM}
            weight={TextWeight.MEDIUM}
            family={FontFamily.MONO}
            lineClamp={1}
          >
            {resourceName}
          </Text>
        </FlexItem>
        <FlexItem
          grow={1}
          basis={PIPELINE_HISTORY_RUN_INFO_RESOURCE_PATH_LABEL_MIN_WIDTH}
          minWidth={0}
          maxWidth="max-content"
        >
          <Flex alignItems={AlignItems.CENTER} gap={8} minWidth={0}>
            <FlexItem minWidth={0}>
              <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY} lineClamp={1}>
                {label}
              </Text>
            </FlexItem>
            <FlexItem shrink={0}>
              <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY} family={FontFamily.MONO}>
                /
              </Text>
            </FlexItem>
          </Flex>
        </FlexItem>
        {tag && (
          <FlexItem shrink={0}>
            <Chip label={tag} size={ChipSize.X_SMALL} variant={ChipVariant.SECONDARY} />
          </FlexItem>
        )}
      </Flex>
    </Tooltip>
  );
};

export default PipelineHistoryRunInfoResourcePath;
