import { type FC, useState } from "react";

import { usePipelineTransformFieldsState } from "@/pages/pipelines/components/transform/PipelineTransformFieldsProvider";
import PipelineTransformFieldsStepModalContent from "@/pages/pipelines/components/transform/PipelineTransformFieldsStepModalContent";

const PipelineTransformFieldsStepModal: FC = () => {
  const { draft } = usePipelineTransformFieldsState();
  const [lastDraft, setLastDraft] = useState(draft);
  if (draft !== null && lastDraft !== draft) setLastDraft(draft);

  return (
    lastDraft && (
      <PipelineTransformFieldsStepModalContent draft={lastDraft} isOpen={draft !== null} />
    )
  );
};

export default PipelineTransformFieldsStepModal;
