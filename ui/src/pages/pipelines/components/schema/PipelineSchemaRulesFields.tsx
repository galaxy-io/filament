import { type FC, type PropsWithChildren, useId } from "react";

import { InfoIcon } from "@phosphor-icons/react";

import Icon, { IconVariant } from "@galaxy-io/dls/icons/Icon";
import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Grid from "@galaxy-io/dls/layout/Grid";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";

import {
  PIPELINE_SCHEMA_MODE_TO_DETAILS_MAP,
  PIPELINE_SCHEMA_MODE_TO_LABEL_MAP,
  PIPELINE_SCHEMA_MODES,
} from "@/pages/pipelines/components/schema/constants";
import PipelineSchemaRulesOption from "@/pages/pipelines/components/schema/PipelineSchemaRulesOption";
import {
  PipelineSchemaMode,
  type PipelineSchemaRules,
} from "@/pages/pipelines/components/schema/types";

interface PipelineSchemaRulesFieldsProps {
  rules: PipelineSchemaRules;
  canAsk?: boolean;
  canCheckHourly?: boolean;
  onChange: (rules: PipelineSchemaRules) => void;
}

const PipelineSchemaRulesFields: FC<PropsWithChildren<PipelineSchemaRulesFieldsProps>> = ({
  rules,
  canAsk = true,
  canCheckHourly = true,
  onChange,
  children,
}) => {
  const name = useId();

  return (
    <Flex alignItems={AlignItems.STRETCH} direction={FlexDirection.COLUMN} gap={12} fillWidth>
      <Flex alignItems={AlignItems.CENTER} gap={4}>
        <Text size={TextSize.BODY_SM} weight={TextWeight.MEDIUM} variant={TextVariant.TERTIARY}>
          When the source schema changes
        </Text>
        <Icon
          component={InfoIcon}
          variant={IconVariant.TERTIARY}
          size={14}
          ariaLabel="About schema changes"
          tooltip={
            <Flex
              alignItems={AlignItems.START}
              direction={FlexDirection.COLUMN}
              gap={8}
              maxWidth={320}
            >
              {PIPELINE_SCHEMA_MODES.map((mode) => (
                <Flex
                  alignItems={AlignItems.START}
                  key={mode}
                  direction={FlexDirection.COLUMN}
                  gap={2}
                >
                  <Text size={TextSize.BODY_SM} weight={TextWeight.MEDIUM}>
                    {PIPELINE_SCHEMA_MODE_TO_LABEL_MAP[mode]}
                  </Text>
                  <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                    {PIPELINE_SCHEMA_MODE_TO_DETAILS_MAP[mode]}
                  </Text>
                </Flex>
              ))}
              <Divider />
              <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
                Removed columns, key changes and other type changes always pause the table. New
                tables always ask first.
              </Text>
            </Flex>
          }
        />
      </Flex>
      <Grid columns="repeat(auto-fit, minmax(220px, 1fr))" gap={12}>
        {PIPELINE_SCHEMA_MODES.map((mode) => (
          <PipelineSchemaRulesOption
            key={mode}
            mode={mode}
            name={name}
            isSelected={rules.mode === mode}
            isDisabled={mode === PipelineSchemaMode.ASK && !canAsk}
            onSelect={() => onChange({ ...rules, mode })}
          />
        ))}
      </Grid>
      {!canAsk && (
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          Ask first needs named tables. This pipeline has a route that copies every table.
        </Text>
      )}
      <Flex alignItems={AlignItems.CENTER} gap={8} fillWidth>
        <FlexItem grow={1} minWidth={0}>
          <CheckboxInput
            label="Check every hour"
            isChecked={rules.isHourly && rules.mode !== null && canCheckHourly}
            isDisabled={rules.mode === null || !canCheckHourly}
            onChange={(isHourly) => onChange({ ...rules, isHourly })}
          />
        </FlexItem>
        {children}
      </Flex>
    </Flex>
  );
};

export default PipelineSchemaRulesFields;
