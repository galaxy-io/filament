import type { FC } from "react";

import { styled } from "@linaria/react";

import { IconVariant } from "@galaxy-io/dls/icons/Icon";
import RadioInput from "@galaxy-io/dls/inputs/RadioInput";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { t } from "@galaxy-io/dls/theme/tokens/t";
import Widget, { WidgetVariant } from "@galaxy-io/dls/widget/Widget";

import IconTile from "@/components/IconTile";

import {
  PIPELINE_SCHEMA_MODE_TO_DESCRIPTION_MAP,
  PIPELINE_SCHEMA_MODE_TO_ICON_MAP,
  PIPELINE_SCHEMA_MODE_TO_LABEL_MAP,
  PIPELINE_SCHEMA_RULES_TILE_SIZE,
} from "@/pages/pipelines/components/schema/constants";
import type { PipelineSchemaMode } from "@/pages/pipelines/components/schema/types";

const OptionLabel = styled.label`
  width: 100%;
  padding: ${t.space[12]} ${t.space[16]};

  display: flex;
  align-items: center;
  gap: ${t.space[12]};

  cursor: pointer;

  &:has(input:disabled) {
    cursor: not-allowed;
  }
`;

interface PipelineSchemaRulesOptionProps {
  mode: PipelineSchemaMode;
  name: string;
  isSelected: boolean;
  isDisabled: boolean;
  onSelect: () => void;
}

const PipelineSchemaRulesOption: FC<PipelineSchemaRulesOptionProps> = ({
  mode,
  name,
  isSelected,
  isDisabled,
  onSelect,
}) => (
  <Widget
    variant={isSelected ? WidgetVariant.SECONDARY : WidgetVariant.PRIMARY}
    isSelected={isSelected}
    isDisabled={isDisabled}
    isFlush
  >
    <OptionLabel>
      <RadioInput
        name={name}
        isSelected={isSelected}
        isDisabled={isDisabled}
        onChange={onSelect}
        ariaLabel={PIPELINE_SCHEMA_MODE_TO_LABEL_MAP[mode]}
      />
      <IconTile
        icon={PIPELINE_SCHEMA_MODE_TO_ICON_MAP[mode]}
        size={PIPELINE_SCHEMA_RULES_TILE_SIZE}
        variant={IconVariant.SECONDARY}
      />
      <FlexItem grow={1} minWidth={0}>
        <Flex alignItems={AlignItems.START} direction={FlexDirection.COLUMN} gap={2}>
          <Text>{PIPELINE_SCHEMA_MODE_TO_LABEL_MAP[mode]}</Text>
          <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
            {PIPELINE_SCHEMA_MODE_TO_DESCRIPTION_MAP[mode]}
          </Text>
        </Flex>
      </FlexItem>
    </OptionLabel>
  </Widget>
);

export default PipelineSchemaRulesOption;
