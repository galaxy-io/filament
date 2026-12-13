import type { FC } from "react";

import { styled } from "@linaria/react";
import { CaretDownIcon, CaretUpIcon, PulseIcon } from "@phosphor-icons/react";

import { BeaconSize } from "@galaxy-io/dls/beacons/Beacon";
import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import Box from "@galaxy-io/dls/layout/Box";
import Flex, { AlignItems, JustifyContent } from "@galaxy-io/dls/layout/Flex";
import { FOCUS_RING, INTERACTIVE_RESET } from "@galaxy-io/dls/styles/mixins";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { t } from "@galaxy-io/dls/theme/tokens/t";

import PipelineRunStatusSwatch from "@/components/runs/PipelineRunStatusSwatch";
import { getPipelineRunStatusLabel } from "@/components/runs/utils";

import { usePipelineCanvasActiveRuns } from "@/pages/pipelines/canvas/hooks/usePipelineCanvasActiveRuns";
import { PIPELINE_CANVAS_PANEL_ACTIVITY_CARET_SIZE } from "@/pages/pipelines/canvas/panel/activity/constants";
import PipelineCanvasPanelHeader from "@/pages/pipelines/canvas/panel/PipelineCanvasPanelHeader";

const ActivityHeaderToggle = styled.button`
  ${INTERACTIVE_RESET}
  position: absolute;
  inset: 0;
  cursor: pointer;
  transition: background-color ${t.duration.fast};

  &:hover {
    background-color: ${t.color.background.hovered};
  }

  ${FOCUS_RING}
`;

const ActivityHeaderContent = styled.div`
  position: relative;
  pointer-events: none;
`;

interface PipelineCanvasPanelActivityHeaderProps {
  isOpen: boolean;
  onToggle: () => void;
}

const PipelineCanvasPanelActivityHeader: FC<PipelineCanvasPanelActivityHeaderProps> = ({
  isOpen,
  onToggle,
}) => {
  const [activeRun] = usePipelineCanvasActiveRuns();

  return (
    <Box position="relative">
      <ActivityHeaderToggle
        type="button"
        aria-expanded={isOpen}
        aria-label={isOpen ? "Collapse activity" : "Expand activity"}
        onClick={onToggle}
      />
      <ActivityHeaderContent>
        <PipelineCanvasPanelHeader
          title="Activity"
          icon={PulseIcon}
          hasDivider={isOpen}
          actions={[
            activeRun && (
              <Flex key="running" alignItems={AlignItems.CENTER} gap={8} shrink={0}>
                <PipelineRunStatusSwatch
                  status={activeRun.status}
                  failedResources={activeRun.failedResources}
                  executionStatus={activeRun.executionStatus}
                  size={BeaconSize.SMALL}
                />
                <Text as="span" size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                  {getPipelineRunStatusLabel(
                    activeRun.status,
                    activeRun.failedResources,
                    activeRun.executionStatus,
                  )}
                </Text>
              </Flex>
            ),
            <Flex
              key="caret"
              alignItems={AlignItems.CENTER}
              justifyContent={JustifyContent.CENTER}
              width={t.size.control.small}
              height={t.size.control.small}
              shrink={0}
            >
              <Icon
                component={isOpen ? CaretDownIcon : CaretUpIcon}
                size={PIPELINE_CANVAS_PANEL_ACTIVITY_CARET_SIZE}
                variant={IconVariant.SECONDARY}
              />
            </Flex>,
          ]}
        />
      </ActivityHeaderContent>
    </Box>
  );
};

export default PipelineCanvasPanelActivityHeader;
