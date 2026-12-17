import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import { useConnectionAccess, usePipelineAccess } from "@/api/queries/access";

// Routing the source's webhooks also needs useCanBindWebhook, which the create
// wizard checks once the routed resources are known.
export const useConnectionCanCreatePipeline = (connection: Connection): boolean => {
  const { canUse } = useConnectionAccess({ connectionId: connection.id });
  const { canCreate } = usePipelineAccess();
  return canCreate !== false && canUse !== false;
};
