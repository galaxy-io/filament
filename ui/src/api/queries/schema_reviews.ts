import { create } from "@bufbuild/protobuf";
import { createClient, type Transport } from "@connectrpc/connect";
import {
  createConnectQueryKey,
  type UseQueryOptions,
  useQuery,
  useTransport,
} from "@connectrpc/connect-query";
import {
  type QueryClient,
  useQueryClient,
  useQuery as useTanStackQuery,
} from "@tanstack/react-query";

import type { Pipeline, PipelineVersion } from "@/gen/ingestion/v1/pipelines_pb";
import {
  CheckPipelineSchemaRequestSchema,
  type ListSchemaReviewsRequest,
  ListSchemaReviewsRequestSchema,
  type ListSchemaReviewsResponse,
  type RunInfo,
} from "@/gen/ingestion/v1/runs_pb";
import { IngestionService } from "@/gen/ingestion/v1/service_pb";

import { ACTIVE_RUNS_REFETCH_INTERVAL, PROBE_QUERY_OPTIONS } from "@/api/queries/constants";

import { isRunActive } from "@/utils/runs";

const SCHEMA_REVIEWS_SETTLE_DELAY = 5 * 1000;

export const createListPendingSchemaReviewsInput = (
  pipelineId: Pipeline["id"],
): ListSchemaReviewsRequest =>
  create(ListSchemaReviewsRequestSchema, { pipelineId, pendingOnly: true });

export const createListSchemaReviewsInput = (
  pipelineId: Pipeline["id"],
): ListSchemaReviewsRequest => create(ListSchemaReviewsRequestSchema, { pipelineId });

export const createListSchemaTransitionsInput = (
  pipelineId: Pipeline["id"],
): ListSchemaReviewsRequest =>
  create(ListSchemaReviewsRequestSchema, { pipelineId, includeTransitions: true });

export const createListSchemaReviewsQueryKey = (
  input?: ListSchemaReviewsRequest,
  transport?: Transport,
) =>
  createConnectQueryKey({
    schema: IngestionService.method.listSchemaReviews,
    input,
    transport,
    cardinality: "finite",
  });

const createCheckPipelineSchemaQueryKey = (pipelineId: Pipeline["id"], transport: Transport) =>
  createConnectQueryKey({
    schema: IngestionService.method.checkPipelineSchema,
    input: create(CheckPipelineSchemaRequestSchema, { pipelineId }),
    transport,
    cardinality: "finite",
  });

const getSchemaCheckedAt = (
  queryClient: QueryClient,
  transport: Transport,
  pipelineId: Pipeline["id"],
): number =>
  Math.max(
    0,
    ...queryClient
      .getQueryCache()
      .findAll({ queryKey: createCheckPipelineSchemaQueryKey(pipelineId, transport) })
      .map((query) => query.state.dataUpdatedAt),
  );

export const useListSchemaReviewsQuery = ({
  input,
  runs,
  options = {},
}: {
  input: ListSchemaReviewsRequest;
  runs: RunInfo[];
  options?: UseQueryOptions<
    typeof IngestionService.method.listSchemaReviews.output,
    ListSchemaReviewsResponse
  >;
}) => {
  const queryClient = useQueryClient();
  const transport = useTransport();

  return useQuery(IngestionService.method.listSchemaReviews, input, {
    refetchInterval: ({ state }) => {
      if (runs.some((run) => isRunActive(run))) return ACTIVE_RUNS_REFETCH_INTERVAL;
      if (state.status !== "success") return false;
      const changedAt = Math.max(
        getSchemaCheckedAt(queryClient, transport, input.pipelineId),
        ...runs.map((run) => Number(run.updatedAt)),
      );
      return changedAt + SCHEMA_REVIEWS_SETTLE_DELAY > state.dataUpdatedAt
        ? ACTIVE_RUNS_REFETCH_INTERVAL
        : false;
    },
    ...options,
  });
};

export const useCheckPipelineSchemaQuery = ({
  pipelineId,
  versionId,
  enabled,
}: {
  pipelineId: Pipeline["id"];
  versionId: PipelineVersion["id"];
  enabled: boolean;
}) => {
  const queryClient = useQueryClient();
  const transport = useTransport();

  return useTanStackQuery({
    ...PROBE_QUERY_OPTIONS,
    queryKey: [...createCheckPipelineSchemaQueryKey(pipelineId, transport), versionId],
    queryFn: async () => {
      const response = await createClient(IngestionService, transport).checkPipelineSchema({
        pipelineId,
      });
      void queryClient.invalidateQueries({
        queryKey: createListSchemaReviewsQueryKey(undefined, transport),
      });
      return response;
    },
    enabled,
  });
};
