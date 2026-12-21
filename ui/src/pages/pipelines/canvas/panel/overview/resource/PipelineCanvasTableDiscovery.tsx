import type { FC } from "react";

import CheckboxInput from "@galaxy-io/dls/inputs/CheckboxInput";

import { getCanvasEdgeResource } from "@/pages/pipelines/canvas/graph/serialize";
import {
  usePipelineCanvasActions,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import type { CanvasEdge } from "@/pages/pipelines/canvas/types";

interface PipelineCanvasTableDiscoveryProps {
  edge: CanvasEdge;
  isDisabled: boolean;
  onEnable: () => void;
}

const PipelineCanvasTableDiscovery: FC<PipelineCanvasTableDiscoveryProps> = ({
  edge,
  isDisabled,
  onEnable,
}) => {
  const { edges } = usePipelineCanvasState();
  const { setEdgeConfig } = usePipelineCanvasActions();
  const route = edges.filter((item) => item.source === edge.source && item.target === edge.target);
  if (route.some((item) => !getCanvasEdgeResource(item))) return null;

  const rules = route.filter((item) => item.data?.includePattern);
  const legacy = rules.some(
    (item) => item.data?.includePattern !== "*" || !item.data.reviewMatches,
  );
  const disable = (item: CanvasEdge) => {
    if (item.data)
      setEdgeConfig(item.id, { ...item.data, includePattern: "", reviewMatches: false });
  };

  if (legacy) {
    return (
      <>
        {rules.map((item) => (
          <CheckboxInput
            key={item.id}
            label={`${item.data?.reviewMatches ? "Review" : "Automatically copy"} tables matching ${item.data?.includePattern}`}
            description="Uncheck to remove this saved rule."
            isChecked
            isDisabled={isDisabled}
            onChange={() => disable(item)}
          />
        ))}
      </>
    );
  }

  return (
    <CheckboxInput
      label="Review new tables"
      description="Queue unselected tables from this source for approval before copying them to this destination."
      isChecked={rules.length > 0}
      isDisabled={isDisabled}
      onChange={(enabled) => {
        if (enabled) onEnable();
        else rules.forEach(disable);
      }}
    />
  );
};

export default PipelineCanvasTableDiscovery;
