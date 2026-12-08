import { type FC, useState } from "react";

import { usePipelineTransformFieldsState } from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import PipelineTransformFieldsStepModalContent from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepModalContent";

import { useOverlaySession } from "@/hooks/useOverlaySession";

const PipelineTransformFieldsStepModal: FC = () => {
  const { draft } = usePipelineTransformFieldsState();
  const [lastDraft, setLastDraft] = useState(draft);
  if (draft !== null && lastDraft !== draft) setLastDraft(draft);
  const isOpen = draft !== null;
  const session = useOverlaySession(isOpen);

  return (
    lastDraft && (
      <PipelineTransformFieldsStepModalContent key={session} draft={lastDraft} isOpen={isOpen} />
    )
  );
};

export default PipelineTransformFieldsStepModal;
