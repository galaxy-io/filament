import { createFileRoute, Outlet } from "@tanstack/react-router";

import { identity } from "@/host/identity/routes";

export const Route = createFileRoute("/_app/_filament/settings")({
  ...identity.settingsLayoutRouteOptions,
  component: Outlet,
});
