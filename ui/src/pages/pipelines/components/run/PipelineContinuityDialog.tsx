import { type FC, useState } from "react";

import ConfirmDialog from "@galaxy-io/dls/modal/ConfirmDialog";
import Text from "@galaxy-io/dls/text/Text";

import type { StreamContinuityReview } from "@/gen/ingestion/v1/runs_pb";

import { getErrorMessage } from "@/utils/errors";

interface PipelineContinuityDialogState {
  error?: string;
}
const DEFAULT_STATE: PipelineContinuityDialogState = {};

interface PipelineContinuityDialogProps {
  pipelineName: string;
  reviews: StreamContinuityReview[];
  onClose: () => void;
  onConfirm: () => Promise<void>;
}

const PipelineContinuityDialog: FC<PipelineContinuityDialogProps> = ({
  pipelineName,
  reviews,
  onClose,
  onConfirm,
}) => {
  const [{ error }, setState] = useState(DEFAULT_STATE);
  const handleConfirm = async () => {
    setState(DEFAULT_STATE);
    try {
      await onConfirm();
    } catch (cause) {
      setState({ error: getErrorMessage(cause, "Could not start a new stream. Try again.") });
      throw cause;
    }
  };
  return (
    <ConfirmDialog
      isOpen
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
      header="Start a new stream?"
      description="Filament can’t verify that the saved position still applies. Starting over can duplicate rows in append mode. Cancel to keep the current stream."
      label="Start new stream"
      confirmValue={pipelineName}
      isDestructive
      onConfirm={handleConfirm}
      error={error}
    >
      {reviews.map((review) => (
        <Text key={review.token}>
          {review.route} — {review.reason}
        </Text>
      ))}
    </ConfirmDialog>
  );
};

export default PipelineContinuityDialog;
