import { BookOpenTextIcon, GithubLogoIcon, SlackLogoIcon } from "@phosphor-icons/react";

import GalaxyFilamentWordmark from "@galaxy-io/dls/brand/GalaxyFilamentWordmark";
import type { IdentityConfig } from "@galaxy-io/identity-ui/types";

import { DOCUMENTATION_URL, GITHUB_REPO_URL, SLACK_COMMUNITY_URL } from "@/constants";

export const IDENTITY_SETTINGS_BASE = "/settings";

export const IDENTITY_CONFIG: IdentityConfig = {
  product: { name: "Filament", wordmark: GalaxyFilamentWordmark },
  links: [
    {
      icon: BookOpenTextIcon,
      label: "Documentation",
      description: "Guides, connectors, and deployment",
      url: DOCUMENTATION_URL,
    },
    {
      icon: GithubLogoIcon,
      label: "GitHub",
      description: "Read the source, open an issue",
      url: GITHUB_REPO_URL,
    },
    {
      icon: SlackLogoIcon,
      label: "Slack community",
      description: "Ask questions, share what you build",
      url: SLACK_COMMUNITY_URL,
    },
  ],
  cli: {
    formatLoginCommand: (clientId, origin) =>
      `filament auth login --server ${origin} --client-id ${clientId}`,
  },
};
