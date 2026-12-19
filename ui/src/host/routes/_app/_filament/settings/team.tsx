import { createFileRoute } from "@tanstack/react-router";

import TeamPage from "@galaxy-io/identity-ui/pages/TeamPage";

import { identity } from "@/host/identity/routes";

export const Route = createFileRoute("/_app/_filament/settings/team")({
  ...identity.teamRouteOptions,
  component: TeamPage,
});
