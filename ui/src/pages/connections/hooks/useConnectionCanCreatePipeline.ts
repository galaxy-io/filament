import type { Connection } from "@/gen/ingestion/v1/connections_pb";

import { useConnectionWebhookSpec } from "@/components/webhooks/hooks/useConnectionWebhookSpec";

import { useConnectionAccess, usePipelineAccess } from "@/api/queries/access";

export const useConnectionCanCreatePipeline = (connection: Connection): boolean => {
  const { canUse, canUpdate } = useConnectionAccess({ connectionId: connection.id });
  const { canCreate } = usePipelineAccess();
  const { webhook } = useConnectionWebhookSpec(connection);
  const canRouteWebhook = !webhook || canUpdate !== false;
  return canCreate !== false && canUse !== false && canRouteWebhook;
};
