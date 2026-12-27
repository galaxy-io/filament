import type { FC } from "react";

import ConfirmDialog from "@galaxy-io/dls/modal/ConfirmDialog";

interface PipelineContinuityDialogProps {
  isOpen: boolean;
  onConfirm: () => void;
  onClose: () => void;
}

const PipelineContinuityDialog: FC<PipelineContinuityDialogProps> = ({
  isOpen,
  onConfirm,
  onClose,
}) => (
  <ConfirmDialog
    isOpen={isOpen}
    header="Start a new stream?"
    description="Filament can't confirm where the last run stopped, so this run reads the source from the start. Tables written in append mode can end up with duplicate rows."
    label="Start new stream"
    isDestructive
    onConfirm={onConfirm}
    onOpenChange={(isOpen) => {
      if (!isOpen) onClose();
    }}
  />
);

export default PipelineContinuityDialog;
