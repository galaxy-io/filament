import type { FC } from "react";

import { DotsThreeIcon, WarningIcon } from "@phosphor-icons/react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import Icon, { IconVariant, IconWeight } from "@galaxy-io/dls/icons/Icon";
import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";
import Flex, { AlignItems } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Menu, { MenuItem, MenuSize } from "@galaxy-io/dls/menu/Menu";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily, Placement } from "@galaxy-io/dls/theme/enums";

import { canApprovePipelineSchemaChange } from "@/pages/pipelines/components/schema/changes";
import {
  PIPELINE_SCHEMA_CHANGE_KIND_TO_ALTERNATIVE_MAP,
  PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP,
  PIPELINE_SCHEMA_REVIEW_NAME_WIDTH,
  PIPELINE_SCHEMA_REVIEW_ROW_HEIGHT,
} from "@/pages/pipelines/components/schema/constants";
import {
  type PipelineSchemaChange,
  PipelineSchemaChangeKind,
} from "@/pages/pipelines/components/schema/types";

interface PipelineSchemaReviewModalRowProps {
  change: PipelineSchemaChange;
  sinkName?: string;
  tableDetail?: string;
  canExcludeColumns: boolean;
  isApproved: boolean;
  isAlternative: boolean;
  onApprovedChange: (isApproved: boolean) => void;
  onAlternativeChange: (isAlternative: boolean) => void;
  onEditTable: () => void;
}

const PipelineSchemaReviewModalRow: FC<PipelineSchemaReviewModalRowProps> = ({
  change,
  sinkName,
  tableDetail,
  canExcludeColumns,
  isApproved,
  isAlternative,
  onApprovedChange,
  onAlternativeChange,
  onEditTable,
}) => {
  const alternative =
    change.kind === PipelineSchemaChangeKind.COLUMN_ADDED && !canExcludeColumns
      ? undefined
      : PIPELINE_SCHEMA_CHANGE_KIND_TO_ALTERNATIVE_MAP[change.kind];
  const canApprove = canApprovePipelineSchemaChange(change, isAlternative);
  const isWholeTable = !change.column;
  const name = change.column || "Whole table";
  const label = isAlternative
    ? change.alternativeLabel
    : PIPELINE_SCHEMA_CHANGE_KIND_TO_LABEL_MAP[change.kind];
  const columnDetail = isAlternative ? change.alternativeDetail : change.detail;
  const detail = change.kind === PipelineSchemaChangeKind.TABLE_ADDED ? tableDetail : columnDetail;
  const table = sinkName ? `${change.resource} to ${sinkName}` : change.resource;

  return (
    <Flex
      alignItems={AlignItems.CENTER}
      gap={12}
      padding={[0, 16]}
      height={PIPELINE_SCHEMA_REVIEW_ROW_HEIGHT}
      fillWidth
    >
      <CheckboxInput
        isChecked={isApproved}
        isDisabled={!canApprove}
        onChange={onApprovedChange}
        ariaLabel={`Approve ${name} in ${table}`}
      />
      <FlexItem basis={PIPELINE_SCHEMA_REVIEW_NAME_WIDTH} shrink={0} minWidth={0}>
        <Text
          size={isWholeTable ? TextSize.BODY_MD : TextSize.BODY_SM}
          family={isWholeTable ? FontFamily.SANS : FontFamily.MONO}
          lineClamp={1}
        >
          {name}
        </Text>
      </FlexItem>
      <FlexItem grow={1} minWidth={0}>
        <Flex alignItems={AlignItems.CENTER} gap={8}>
          {!canApprove && (
            <Icon
              component={WarningIcon}
              size={14}
              weight={IconWeight.FILL}
              variant={IconVariant.ERROR}
              tooltip="Can't be approved. Change the table or the destination."
              ariaLabel="Can't be approved"
            />
          )}
          <Text variant={TextVariant.SECONDARY} lineClamp={1}>
            {label}
          </Text>
        </Flex>
      </FlexItem>
      <Text
        size={TextSize.BODY_SM}
        family={FontFamily.MONO}
        variant={TextVariant.TERTIARY}
        lineClamp={1}
      >
        {detail}
      </Text>
      <Menu
        size={MenuSize.SMALL}
        placement={Placement.BOTTOM_END}
        trigger={
          <Button
            icon={DotsThreeIcon}
            size={ButtonSize.SMALL}
            variant={ButtonVariant.TERTIARY}
            ariaLabel={`Options for ${name} in ${table}`}
          />
        }
      >
        {alternative && (
          <MenuItem
            label={isAlternative ? alternative.undoAction : alternative.action}
            onSelect={() => onAlternativeChange(!isAlternative)}
          />
        )}
        <MenuItem label="Edit table" onSelect={onEditTable} />
      </Menu>
    </Flex>
  );
};

export default PipelineSchemaReviewModalRow;
