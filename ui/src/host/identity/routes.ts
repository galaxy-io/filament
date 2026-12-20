import { createIdentityRoutes } from "@galaxy-io/identity-ui/routes";

import { queryClient } from "@/host/api/queryClient";
import { transport } from "@/host/api/transport";

export const identity = createIdentityRoutes({ queryClient, transport });
