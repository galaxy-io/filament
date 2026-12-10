import { usePipelineParams } from "@/module/hooks";

import { useSuspensePipelineAccess } from "@/api/queries/access";

export const usePipelineCanEdit = (): boolean => {
  const { id } = usePipelineParams();
  return useSuspensePipelineAccess(id).canUpdate !== false;
};
