import type { FC } from "react";

import { WarningIcon } from "@phosphor-icons/react";

import Beacon, { BeaconShape, BeaconSize } from "@galaxy-io/dls/beacons/Beacon";
import Chip, { ChipSize, ChipVariant } from "@galaxy-io/dls/chips/Chip";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import Text, { TextSize } from "@galaxy-io/dls/text/Text";

const NO_WARNINGS: string[] = [];

interface PipelineTransformFieldsIssuesChipProps {
  issues: string[];
  warnings?: string[];
  pending?: string | null;
}

const PipelineTransformFieldsIssuesChip: FC<PipelineTransformFieldsIssuesChipProps> = ({
  issues,
  warnings = NO_WARNINGS,
  pending = null,
}) => {
  if (issues.length === 0 && pending !== null) {
    return (
      <Chip
        label={pending}
        color="blue"
        size={ChipSize.SMALL}
        leading={
          <Beacon shape={BeaconShape.SQUARE} color="blue" size={BeaconSize.X_SMALL} isPulse />
        }
      />
    );
  }
  const messages = issues.length > 0 ? issues : warnings;
  if (messages.length === 0) return null;
  return (
    <Chip
      label={issues.length > 0 ? "Invalid" : "Warning"}
      icon={WarningIcon}
      variant={issues.length > 0 ? ChipVariant.ERROR : ChipVariant.WARNING}
      isPill
      tooltip={
        <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={4}>
          {messages.map((message, index) => (
            // biome-ignore lint/suspicious/noArrayIndexKey: the same message can repeat
            <Text key={index} size={TextSize.BODY_SM}>
              {message}
            </Text>
          ))}
        </Flex>
      }
    />
  );
};

export default PipelineTransformFieldsIssuesChip;
