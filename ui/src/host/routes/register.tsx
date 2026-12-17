import { createFileRoute } from "@tanstack/react-router";

import RegisterPage from "@galaxy-io/identity-ui/pages/RegisterPage";

import { identity } from "@/host/identity/routes";

export const Route = createFileRoute("/register")({
  ...identity.registerRouteOptions,
  component: RegisterPage,
});
