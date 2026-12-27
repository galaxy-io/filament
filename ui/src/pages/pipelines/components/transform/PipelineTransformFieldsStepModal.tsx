import { type FC, useState } from "react";

import { useOverlaySession } from "@galaxy-io/dls/hooks/useOverlaySession";

import { usePipelineTransformFieldsState } from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import PipelineTransformFieldsStepModalContent from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepModalContent";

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
