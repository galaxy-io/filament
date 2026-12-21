import { type FC, useState } from "react";

import Button, { ButtonSize, ButtonVariant } from "@galaxy-io/dls/buttons/Button";
import { InputSize } from "@galaxy-io/dls/inputs/Input";
import TextInput from "@galaxy-io/dls/inputs/TextInput";
import Flex, { AlignItems, FlexDirection } from "@galaxy-io/dls/layout/Flex";
import FlexItem from "@galaxy-io/dls/layout/FlexItem";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";

import type { SchemaColumn } from "@/gen/ingestion/v1/runs_pb";

interface Props {
  column: SchemaColumn;
  current?: string;
  onApply: (size: string) => void;
  onCancel: () => void;
}
const PipelineColumnSize: FC<Props> = ({ column, current, onApply, onCancel }) => {
  const decimal = column.type === "decimal";
  const size = current?.match(/\d+/g);
  const [width, setWidth] = useState(
    size?.[0] ?? String(decimal ? column.precision : column.length),
  );
  const [scale, setScale] = useState(size?.[1] ?? String(column.scale));
  const n = Number(width);
  const s = Number(scale);
  const valid =
    /^[1-9]\d*$/.test(width) &&
    (decimal
      ? /^\d+$/.test(scale) &&
        n <= 1000 &&
        s >= column.scale &&
        n - s >= column.precision - column.scale &&
        n > column.precision
      : n > Number(column.length) && n <= 10485760);
  const label = decimal ? "Precision" : "Length";
  return (
    <Flex alignItems={AlignItems.CENTER} gap={8} fillWidth>
      <Text size={TextSize.BODY_SM}>Widen {column.name}</Text>
      <FlexItem basis={108}>
        <Flex direction={FlexDirection.COLUMN} gap={4}>
          <Text size={TextSize.BODY_SM}>{label}</Text>
          <TextInput
            value={width}
            onChange={setWidth}
            ariaLabel={label}
            placeholder={decimal ? "12..." : "64..."}
            size={InputSize.SMALL}
            fillWidth
            autoFocus
          />
        </Flex>
      </FlexItem>
      {decimal && (
        <FlexItem basis={88}>
          <Flex direction={FlexDirection.COLUMN} gap={4}>
            <Text size={TextSize.BODY_SM}>Scale</Text>
            <TextInput
              value={scale}
              onChange={setScale}
              ariaLabel="Scale"
              placeholder="2..."
              size={InputSize.SMALL}
              fillWidth
            />
          </Flex>
        </FlexItem>
      )}
      <Button
        size={ButtonSize.SMALL}
        label="Apply to draft"
        isDisabled={!valid}
        onClick={() => onApply(decimal ? `decimal(${n},${s})` : `varchar(${n})`)}
      />
      <Button
        size={ButtonSize.SMALL}
        variant={ButtonVariant.SECONDARY}
        label="Cancel"
        onClick={onCancel}
      />
      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
        {decimal
          ? "Increase precision and preserve whole and fractional digits."
          : `Enter a length greater than ${column.length}.`}
      </Text>
    </Flex>
  );
};
export default PipelineColumnSize;
