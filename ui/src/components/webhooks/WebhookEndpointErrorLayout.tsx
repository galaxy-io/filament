import type { FC } from "react";

import type { ConnectError } from "@connectrpc/connect";

import Box from "@galaxy-io/dls/layout/Box";
import ErrorLayout, { ErrorLayoutSize } from "@galaxy-io/dls/layout/ErrorLayout";

import { IS_DEBUG } from "@/constants";

import { getErrorMessage, isUnimplementedError } from "@/utils/errors";

interface WebhookEndpointErrorLayoutProps {
  error: ConnectError | null;
}

const WebhookEndpointErrorLayout: FC<WebhookEndpointErrorLayoutProps> = ({ error }) => {
  if (isUnimplementedError(error)) {
    return (
      <Box padding={12}>
        <ErrorLayout
          size={ErrorLayoutSize.SMALL}
          header="Webhooks unavailable"
          description="This server needs PostgreSQL to run webhook endpoints."
        />
      </Box>
    );
  }

  return (
    <Box padding={12}>
      <ErrorLayout
        size={ErrorLayoutSize.SMALL}
        header="Failed to load endpoint"
        description={getErrorMessage(error, "The webhook endpoint could not be loaded.")}
        detail={IS_DEBUG ? error?.message : undefined}
      />
    </Box>
  );
};

export default WebhookEndpointErrorLayout;
