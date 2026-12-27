import { createFileRoute } from "@tanstack/react-router";

import LoginPage from "@galaxy-io/identity-ui/pages/LoginPage";

import { identity } from "@/host/identity/routes";

export const Route = createFileRoute("/login")({
  ...identity.loginRouteOptions,
  component: LoginPage,
});
