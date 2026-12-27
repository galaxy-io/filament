import { createFileRoute } from "@tanstack/react-router";

import ServiceAccountsPage from "@galaxy-io/identity-ui/pages/ServiceAccountsPage";

import { identity } from "@/host/identity/routes";

export const Route = createFileRoute("/_app/_filament/settings/service-accounts")({
  ...identity.serviceAccountsRouteOptions,
  component: ServiceAccountsPage,
});
