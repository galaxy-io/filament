export const PROBE_QUERY_OPTIONS = {
  retry: false,
  networkMode: "always",
  staleTime: Number.POSITIVE_INFINITY,
  refetchOnWindowFocus: false,
} as const;

export const ACTIVE_RUNS_REFETCH_INTERVAL = 3 * 1000;
export const SCHEDULED_REFETCH_MAX_INTERVAL = 60 * 1000;

export const ACTIVE_PIPELINE_RUNS_PAGE_SIZE = 8;

export const ALCHEMY_BUILD_REFETCH_INTERVAL = 2 * 1000;

export const ALCHEMY_QUERY_OPTIONS = {
  retry: false,
  staleTime: 30 * 1000,
} as const;

export const ACCESS_KIND_CONNECTION = "filament.connection";
export const ACCESS_KIND_MEMBER = "filament.member";
export const ACCESS_KIND_PIPELINE = "filament.pipeline";
