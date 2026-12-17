import { create, type DescMethod, type MessageInitShape, toBinary } from "@bufbuild/protobuf";
import type { Transport } from "@connectrpc/connect";
import {
  createQueryOptions,
  useQuery,
  useSuspenseQuery,
  useTransport,
} from "@connectrpc/connect-query";
import { usePrefetchQuery, useSuspenseQueries } from "@tanstack/react-query";

import type { ListMembersResponse } from "@/gen/auth/v1/members_pb";
import { AuthService } from "@/gen/auth/v1/service_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import { IngestionService } from "@/gen/ingestion/v1/service_pb";
import {
  type Call,
  CallCheckService,
  CallSchema,
  type CheckCallsResponse,
} from "@/gen/latchkey/v1/calls_pb";

// A grant made in Latchkey's admin UI gives this page nothing to refetch on,
// so an answer is asked again every minute while it is shown.
const REFETCH_INTERVAL_MS = 60_000;

/** call pairs a method with the request the caller would send. */
export const call = <M extends DescMethod>(
  method: M,
  request: MessageInitShape<M["input"]>,
): Call =>
  create(CallSchema, {
    procedure: `/${method.parent.typeName}/${method.name}`,
    request: toBinary(method.input, create(method.input, request)),
  });

const checkCalls = (calls: Call[]) => ({ calls });

/** One answer per call, in order, or undefined until it is known. */
export const useCallsAllowed = (calls: Call[]): boolean[] | undefined =>
  useQuery(CallCheckService.method.checkCalls, checkCalls(calls), {
    enabled: calls.length > 0,
    refetchInterval: REFETCH_INTERVAL_MS,
    select: (response) => response.allowed,
  }).data;

/** True only when every call is allowed. Hide an action only on false. */
export const useCanCall = (calls: Call[]): boolean | undefined =>
  useQuery(CallCheckService.method.checkCalls, checkCalls(calls), {
    refetchInterval: REFETCH_INTERVAL_MS,
    select: (response) => response.allowed.every(Boolean),
  }).data;

// Each flag is the call its action makes. An action that makes several
// calls is allowed only when all of them are.

const pipelineCalls = (pipelineId?: Pipeline["id"]) => [
  call(IngestionService.method.createPipeline, {}),
  ...(pipelineId
    ? [
        call(IngestionService.method.updatePipeline, { pipelineId }),
        call(IngestionService.method.runPipeline, { pipelineId }),
        call(IngestionService.method.deletePipeline, { id: pipelineId }),
      ]
    : []),
];

const getPipelineAccess = (allowed: boolean[] | undefined) => ({
  canCreate: allowed?.[0],
  canUpdate: allowed?.[1],
  canInvoke: allowed?.[2],
  canDelete: allowed?.[3],
});

const connectionCalls = (connectionId?: Connection["id"]) => [
  call(IngestionService.method.createConnection, {}),
  ...(connectionId
    ? [
        call(IngestionService.method.updateConnection, { connection: { id: connectionId } }),
        call(IngestionService.method.validateConfig, { connectionId }),
        call(IngestionService.method.deleteConnection, { id: connectionId }),
      ]
    : []),
];

const both = (a: boolean | undefined, b: boolean | undefined) =>
  a === undefined || b === undefined ? undefined : a && b;

const getConnectionAccess = (allowed: boolean[] | undefined) => ({
  canCreate: allowed?.[0],
  canUpdate: allowed?.[1],
  canUse: allowed?.[2],
  // The edit form validates before it saves.
  canEdit: both(allowed?.[1], allowed?.[2]),
  canDelete: allowed?.[3],
});

const TEAM_CALLS = [call(AuthService.method.inviteMember, {})];

const getTeamAccess = (
  access: CheckCallsResponse | undefined,
  members: ListMembersResponse | undefined,
) => {
  if (!access) {
    return { canManage: undefined, isEnforced: undefined };
  }
  return {
    canManage: access.enforced ? access.allowed[0] : members?.canManage,
    isEnforced: access.enforced,
  };
};

const allowedOf = (response: CheckCallsResponse) => response.allowed;

// A pipeline the wizard has not created yet has no bindings, so calls on it
// are answered from tenant-wide grants alone. Its webhook binding and
// notifiers need update on it, and a schedule needs invoke.
const NEW_PIPELINE_ID = "new";

const NEW_PIPELINE_CALLS = [
  call(IngestionService.method.updatePipeline, { pipelineId: NEW_PIPELINE_ID }),
  call(IngestionService.method.runPipeline, { pipelineId: NEW_PIPELINE_ID }),
];

/** What the caller may do to the pipeline the create wizard is about to make. */
export const useNewPipelineAccess = () => {
  const allowed = useCallsAllowed(NEW_PIPELINE_CALLS);
  return { canUpdate: allowed?.[0], canInvoke: allowed?.[1] };
};

/**
 * Whether the caller may bind a source's webhook endpoint to the pipeline the
 * create wizard makes, which updates the connection and the new pipeline.
 */
export const useCanBindWebhook = (connectionId?: Connection["id"]) => {
  const { canUpdate } = useConnectionAccess({ connectionId });
  const { canUpdate: canUpdateNewPipeline } = useNewPipelineAccess();
  return both(canUpdate, canUpdateNewPipeline);
};

export const usePipelineAccess = ({
  pipelineId,
  transport,
}: {
  pipelineId?: Pipeline["id"];
  transport?: Transport;
} = {}) => {
  const { data } = useQuery(
    CallCheckService.method.checkCalls,
    checkCalls(pipelineCalls(pipelineId)),
    { transport, refetchInterval: REFETCH_INTERVAL_MS, select: allowedOf },
  );
  return getPipelineAccess(data);
};

export const usePrefetchPipelineAccess = (pipelineId?: Pipeline["id"]) => {
  const transport = useTransport();
  usePrefetchQuery(
    createQueryOptions(CallCheckService.method.checkCalls, checkCalls(pipelineCalls(pipelineId)), {
      transport,
    }),
  );
};

export const useSuspensePipelineAccess = (pipelineId?: Pipeline["id"]) => {
  const { data } = useSuspenseQuery(
    CallCheckService.method.checkCalls,
    checkCalls(pipelineCalls(pipelineId)),
    { refetchInterval: REFETCH_INTERVAL_MS },
  );
  return getPipelineAccess(data.allowed);
};

export const useConnectionAccess = ({
  connectionId,
  transport,
}: {
  connectionId?: Connection["id"];
  transport?: Transport;
} = {}) => {
  const { data } = useQuery(
    CallCheckService.method.checkCalls,
    checkCalls(connectionCalls(connectionId)),
    { transport, refetchInterval: REFETCH_INTERVAL_MS, select: allowedOf },
  );
  return getConnectionAccess(data);
};

export const usePrefetchConnectionAccess = (connectionId?: Connection["id"]) => {
  const transport = useTransport();
  usePrefetchQuery(
    createQueryOptions(
      CallCheckService.method.checkCalls,
      checkCalls(connectionCalls(connectionId)),
      { transport },
    ),
  );
};

export const useSuspenseConnectionAccess = (connectionId?: Connection["id"]) => {
  const { data } = useSuspenseQuery(
    CallCheckService.method.checkCalls,
    checkCalls(connectionCalls(connectionId)),
    { refetchInterval: REFETCH_INTERVAL_MS },
  );
  return getConnectionAccess(data.allowed);
};

export const useTeamAccess = ({ enabled = true }: { enabled?: boolean } = {}) => {
  const { data: access } = useQuery(CallCheckService.method.checkCalls, checkCalls(TEAM_CALLS), {
    enabled,
    refetchInterval: REFETCH_INTERVAL_MS,
  });
  const { data: members } = useQuery(AuthService.method.listMembers, {}, { enabled });
  return getTeamAccess(access, members);
};

export const useSuspenseTeamAccess = () => {
  const transport = useTransport();
  const [{ data: access }, { data: members }] = useSuspenseQueries({
    queries: [
      createQueryOptions(CallCheckService.method.checkCalls, checkCalls(TEAM_CALLS), {
        transport,
      }),
      createQueryOptions(AuthService.method.listMembers, {}, { transport }),
    ],
  });
  return getTeamAccess(access, members);
};
