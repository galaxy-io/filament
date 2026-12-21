import { createContext, type FC, type PropsWithChildren, useContext, useState } from "react";

import type { PipelineVersion } from "@/gen/ingestion/v1/pipelines_pb";

import PipelineCanvasProvider, {
  usePipelineCanvasActions,
  usePipelineCanvasReadOnly,
  usePipelineCanvasState,
} from "@/pages/pipelines/canvas/providers/canvas/PipelineCanvasProvider";
import { usePipelineHasUnsavedChanges } from "@/pages/pipelines/hooks/usePipelineHasUnsavedChanges";
import PipelineSchemaInbox from "@/pages/pipelines/schema/PipelineSchemaInbox";
import { type ReviewRow, useSchemaReviews } from "@/pages/pipelines/schema/useSchemaReviews";

import { useFilamentMatchRoute, usePipelineParams } from "@/module/hooks";
import { FilamentPath } from "@/module/paths";

import { useGetConnectionQueries } from "@/api/queries/connections";
import { usePipelineSchemaCheck } from "@/api/queries/runs";

interface Session {
  rows: ReviewRow[];
  active?: ReviewRow;
}
const Context = createContext<{
  count: number;
  open: (row?: ReviewRow) => void;
  check?: ReturnType<typeof usePipelineSchemaCheck>;
} | null>(null);
export const useSchemaReviewModal = () => useContext(Context);

const PipelineSchemaReviewProvider: FC<PropsWithChildren<{ version?: PipelineVersion }>> = ({
  children,
  version,
}) => {
  const { id } = usePipelineParams();
  const matchRoute = useFilamentMatchRoute();
  const graph = usePipelineCanvasState();
  const { loadGraph } = usePipelineCanvasActions();
  const readOnly = usePipelineCanvasReadOnly();
  const dirty = usePipelineHasUnsavedChanges();
  const [session, setSession] = useState<Session>();
  const saved = version?.graph;
  const eligible =
    !readOnly &&
    saved?.edges.length &&
    saved.edges.every((edge) => edge.resource && !Object.keys(edge.transform ?? {}).length);
  const ids = eligible ? [...new Set(saved.nodes.map((node) => node.connectionId))] : [];
  const { connections } = useGetConnectionQueries(ids);
  const supported =
    ids.length > 0 &&
    connections.length === ids.length &&
    connections.every(({ connector }) => connector === "postgres" || connector === "mysql");
  const check = usePipelineSchemaCheck(
    id,
    version?.id ?? "",
    supported && !session,
    !!matchRoute(FilamentPath.PIPELINE_SCHEMA, { params: { id } }),
  );
  const { pending, isError } = useSchemaReviews(true, !!session);
  const open = (row?: ReviewRow) => {
    const rows =
      row && !pending.some((item) => item.edge.id === row.edge.id && item.resource === row.resource)
        ? [row, ...pending]
        : pending;
    setSession({ rows, active: row });
  };
  return (
    <Context.Provider
      value={
        readOnly ? null : { count: pending.length, open, check: supported ? check : undefined }
      }
    >
      {children}
      {session && (
        <PipelineCanvasProvider graph={graph} graphKey="review">
          <PipelineSchemaInbox
            rows={session.rows}
            active={session.active}
            draft={dirty}
            parent={graph}
            latest={pending}
            failed={isError}
            onClose={() => setSession(undefined)}
            onApply={loadGraph}
          />
        </PipelineCanvasProvider>
      )}
    </Context.Provider>
  );
};
export default PipelineSchemaReviewProvider;
