import { useState } from "react";

import { canApprovePipelineSchemaChange } from "@/pages/pipelines/components/schema/changes";
import type {
  PipelineSchemaChange,
  PipelineSchemaDecision,
} from "@/pages/pipelines/components/schema/types";

interface PipelineSchemaDecisionsState {
  tickedIds: PipelineSchemaChange["id"][] | null;
  alternativeIds: PipelineSchemaChange["id"][];
}

const DEFAULT_STATE: PipelineSchemaDecisionsState = { tickedIds: null, alternativeIds: [] };

const toggleId = (
  ids: PipelineSchemaChange["id"][],
  id: PipelineSchemaChange["id"],
  isIncluded: boolean,
): PipelineSchemaChange["id"][] => {
  const others = ids.filter((candidate) => candidate !== id);
  return isIncluded ? [...others, id] : others;
};

export const usePipelineSchemaDecisions = (changes: PipelineSchemaChange[]) => {
  const [state, setState] = useState<PipelineSchemaDecisionsState>(DEFAULT_STATE);
  if (state.tickedIds === null && changes.length > 0) {
    setState((prev) => ({ ...prev, tickedIds: changes.map((change) => change.id) }));
  }

  const tickedIds = new Set(state.tickedIds);
  const alternativeIds = new Set(state.alternativeIds);
  const decisions: PipelineSchemaDecision[] = changes
    .filter((change) => tickedIds.has(change.id))
    .map((change) => ({ change, isAlternative: alternativeIds.has(change.id) }))
    .filter(({ change, isAlternative }) => canApprovePipelineSchemaChange(change, isAlternative));

  const setApproved = (id: PipelineSchemaChange["id"], isApproved: boolean) =>
    setState((prev) => ({ ...prev, tickedIds: toggleId(prev.tickedIds ?? [], id, isApproved) }));

  const setAlternative = (id: PipelineSchemaChange["id"], isAlternative: boolean) =>
    setState((prev) => ({
      tickedIds: toggleId(prev.tickedIds ?? [], id, true),
      alternativeIds: toggleId(prev.alternativeIds, id, isAlternative),
    }));

  return { decisions, alternativeIds, setApproved, setAlternative };
};
