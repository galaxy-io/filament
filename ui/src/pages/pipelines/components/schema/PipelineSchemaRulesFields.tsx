import { type FC, useId } from "react";

import Field from "@galaxy-io/dls/inputs/Field";
import Divider from "@galaxy-io/dls/layout/Divider";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import Grid from "@galaxy-io/dls/layout/Grid";
import Text, { TextSize, TextVariant, TextWeight } from "@galaxy-io/dls/text/Text";

import {
  PIPELINE_SCHEMA_MODE_TO_DETAILS_MAP,
  PIPELINE_SCHEMA_MODE_TO_LABEL_MAP,
  PIPELINE_SCHEMA_MODES,
} from "@/pages/pipelines/components/schema/constants";
import PipelineSchemaRulesOption from "@/pages/pipelines/components/schema/PipelineSchemaRulesOption";
import { PipelineSchemaMode } from "@/pages/pipelines/components/schema/types";

interface PipelineSchemaRulesFieldsProps {
  mode: PipelineSchemaMode | null;
  canAsk?: boolean;
  onChange: (mode: PipelineSchemaMode) => void;
}

const PipelineSchemaRulesFields: FC<PipelineSchemaRulesFieldsProps> = ({
  mode: selectedMode,
  canAsk = true,
  onChange,
}) => {
  const name = useId();

  return (
    <Flex alignItems={AlignItems.STRETCH} direction={FlexDirection.COLUMN} gap={12} fillWidth>
      <Field
        label="When the source schema changes"
        labelTooltip={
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
              Removed columns, key changes and other type changes always pause the table. New tables
              always ask first.
            </Text>
          </Flex>
        }
        fillWidth
      >
        <Grid columns="repeat(auto-fit, minmax(220px, 1fr))" gap={12} fillWidth>
          {PIPELINE_SCHEMA_MODES.map((mode) => (
            <PipelineSchemaRulesOption
              key={mode}
              mode={mode}
              name={name}
              isSelected={mode === selectedMode}
              isDisabled={mode === PipelineSchemaMode.ASK && !canAsk}
              onSelect={() => onChange(mode)}
            />
          ))}
        </Grid>
      </Field>
      {!canAsk && (
        <Text size={TextSize.BODY_SM} variant={TextVariant.SECONDARY}>
          Ask first needs named tables. This pipeline has a route that copies every table.
        </Text>
      )}
    </Flex>
  );
};

export default PipelineSchemaRulesFields;
