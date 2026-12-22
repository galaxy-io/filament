import { create } from "@bufbuild/protobuf";
import { createClient, type Transport } from "@connectrpc/connect";
import {
  createConnectQueryKey,
  type UseQueryOptions,
  useQuery,
  useTransport,
} from "@connectrpc/connect-query";
import { useQueryClient, useQuery as useTanStackQuery } from "@tanstack/react-query";

import type { Pipeline, PipelineVersion } from "@/gen/ingestion/v1/pipelines_pb";
import {
  CheckPipelineSchemaRequestSchema,
  type ListSchemaReviewsRequest,
  ListSchemaReviewsRequestSchema,
  type ListSchemaReviewsResponse,
} from "@/gen/ingestion/v1/runs_pb";
import { IngestionService } from "@/gen/ingestion/v1/service_pb";

export const SCHEMA_REVIEWS_REFETCH_INTERVAL = 30 * 1000;
const SCHEMA_CHECK_STALE_TIME = 60 * 1000;
const SCHEMA_CHECK_SETTLE_DELAY = 1000;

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

export const useListSchemaReviewsQuery = ({
  input,
  options = {},
}: {
  input: ListSchemaReviewsRequest;
  options?: UseQueryOptions<
    typeof IngestionService.method.listSchemaReviews.output,
    ListSchemaReviewsResponse
  >;
}) =>
  useQuery(IngestionService.method.listSchemaReviews, input, {
    refetchInterval: SCHEMA_REVIEWS_REFETCH_INTERVAL,
    ...options,
  });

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
  const input = create(CheckPipelineSchemaRequestSchema, { pipelineId });

  return useTanStackQuery({
    queryKey: [
      ...createConnectQueryKey({
        schema: IngestionService.method.checkPipelineSchema,
        input,
        transport,
        cardinality: "finite",
      }),
      versionId,
    ],
    queryFn: async () => {
      const response = await createClient(IngestionService, transport).checkPipelineSchema(input);
      await new Promise((resolve) => setTimeout(resolve, SCHEMA_CHECK_SETTLE_DELAY));
      await queryClient.invalidateQueries({
        queryKey: createListSchemaReviewsQueryKey(undefined, transport),
      });
      return response;
    },
    enabled,
    retry: false,
    staleTime: SCHEMA_CHECK_STALE_TIME,
  });
};
