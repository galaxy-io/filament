import type { FC } from "react";

import SelectInput, { SelectInputVariant } from "@galaxy-io/dls/inputs/SelectInput";
import Box from "@galaxy-io/dls/layout/Box";
import Text, { TextSize, TextVariant } from "@galaxy-io/dls/text/Text";
import { FontFamily } from "@galaxy-io/dls/theme/enums";

import { ReadMode } from "@/gen/ingestion/v1/common_pb";

import {
  useCreatePipelineModalActions,
  useCreatePipelineModalState,
} from "@/pages/pipelines/components/create/CreatePipelineModalProvider";
import type { CreatePipelineModalResourceRow } from "@/pages/pipelines/components/create/types";
import { getCursorSelectOptions } from "@/pages/pipelines/components/resource/utils";

interface CreatePipelineModalResourcesCursorCellProps {
  row: CreatePipelineModalResourceRow;
}

const CreatePipelineModalResourcesCursorCell: FC<CreatePipelineModalResourcesCursorCellProps> = ({
  row,
}) => {
  const { activeSinkId } = useCreatePipelineModalState();
  const { setResourceCursor, setResourceCustomCursor } = useCreatePipelineModalActions();

  if (!row.isSelected || row.readMode !== ReadMode.INCREMENTAL) {
    return (
      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
        —
      </Text>
    );
  }

  if (!row.cursorOptions.length) {
    if (row.cursorExpression !== "") {
      return (
        <Text size={TextSize.BODY_SM} family={FontFamily.MONO} lineClamp={1}>
          {row.cursorExpression}
        </Text>
      );
    }
    return (
      <Text size={TextSize.BODY_SM} variant={TextVariant.TERTIARY}>
        {row.managedIncremental ? "Source-managed" : "Auto"}
      </Text>
    );
  }

  const options = getCursorSelectOptions(row.cursorOptions);
  const hasExpression = row.cursorExpression !== "";

  const handleCursorChange = (id: string | null) => {
    if (id === null) return;
    setResourceCursor({ sinkId: activeSinkId, resource: row.name, cursorField: id });
    if (hasExpression) {
      setResourceCustomCursor({
        sinkId: activeSinkId,
        resource: row.name,
        customCursor: { expression: "", start: row.cursorStart },
      });
    }
  };

  return (
    <Box fillWidth minWidth={0}>
      <SelectInput
        options={options}
        value={hasExpression ? null : row.cursorField || null}
        onChange={handleCursorChange}
        placeholder={hasExpression ? row.cursorExpression : "Select a column..."}
        ariaLabel={`Cursor for ${row.displayName}`}
        variant={SelectInputVariant.BASE}
        fillWidth
      />
    </Box>
  );
};

export default CreatePipelineModalResourcesCursorCell;
