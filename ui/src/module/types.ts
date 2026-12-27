export enum Flow {
  CREATE_CONNECTION = "CREATE_CONNECTION",
  EDIT_CONNECTION = "EDIT_CONNECTION",
  CREATE_PIPELINE = "CREATE_PIPELINE",
  RUN_PIPELINE = "RUN_PIPELINE",
  REVIEW_SCHEMA = "REVIEW_SCHEMA",
}

declare module "@tanstack/react-router" {
  interface StaticDataRouteOption {
    filament?: boolean;
  }
}

export enum FilamentNavItem {
  OBSERVABILITY = "OBSERVABILITY",
  PIPELINES = "PIPELINES",
  SOURCES = "SOURCES",
  SINKS = "SINKS",
}

export enum GalaxyProduct {
  ALCHEMY = "alchemy",
  FILAMENT = "filament",
}

export type GalaxyProductUrls = Partial<Record<GalaxyProduct, string>>;
