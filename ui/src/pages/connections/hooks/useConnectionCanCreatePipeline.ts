import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import { useConnectionWebhookSpec } from "@/components/webhooks/hooks/useConnectionWebhookSpec";

import { useConnectionAccess, useNewPipelineAccess, usePipelineAccess } from "@/api/queries/access";

export const useConnectionCanCreatePipeline = (connection: Connection): boolean => {
  const { canUse, canUpdate } = useConnectionAccess({ connectionId: connection.id });
  const { canCreate } = usePipelineAccess();
  const { canUpdate: canUpdateNew } = useNewPipelineAccess();
  const { webhook } = useConnectionWebhookSpec(connection);
  // Binding the endpoint updates the connection and the new pipeline.
  const canRouteWebhook = !webhook || (canUpdate !== false && canUpdateNew !== false);
  return canCreate !== false && canUse !== false && canRouteWebhook;
};
