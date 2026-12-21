import { createFileRoute } from "@tanstack/react-router";

import InvitePage from "@galaxy-io/identity-ui/pages/InvitePage";

import { identity } from "@/host/identity/routes";

export const Route = createFileRoute("/invite/$token")({
  ...identity.inviteRouteOptions,
  component: InvitePage,
});
