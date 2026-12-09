import { create } from "@bufbuild/protobuf";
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
import {
  AccessCheckSchema,
  CheckAccessRequestSchema,
  type CheckAccessResponse,
  CheckAccessResponseSchema,
} from "@/gen/ingestion/v1/access_pb";
import type { Connection } from "@/gen/ingestion/v1/connections_pb";
import type { Pipeline } from "@/gen/ingestion/v1/pipelines_pb";
import { IngestionService } from "@/gen/ingestion/v1/service_pb";
import { Action } from "@/gen/latchkey/v1/common_pb";

import {
  ACCESS_KIND_CONNECTION,
  ACCESS_KIND_MEMBER,
  ACCESS_KIND_PIPELINE,
} from "@/api/queries/constants";

const UNKNOWN_ACCESS_RESPONSE = create(CheckAccessResponseSchema);

const PIPELINE_RESOURCE_ACTIONS = [Action.UPDATE, Action.INVOKE, Action.DELETE];

const CONNECTION_RESOURCE_ACTIONS = [Action.UPDATE, Action.DELETE, Action.USE];

const createAccessCheck = (kind: string, action: Action, resourceId = "") =>
  create(AccessCheckSchema, { kind, action, resourceId });

const createCheckResourceAccessInput = (
  kind: string,
  resourceActions: Action[],
  resourceId: string | undefined,
) =>
  create(CheckAccessRequestSchema, {
    checks: [
      createAccessCheck(kind, Action.CREATE),
      ...(resourceId
        ? resourceActions.map((action) => createAccessCheck(kind, action, resourceId))
        : []),
    ],
  });

const createCheckPipelineAccessInput = (pipelineId?: Pipeline["id"]) =>
  createCheckResourceAccessInput(ACCESS_KIND_PIPELINE, PIPELINE_RESOURCE_ACTIONS, pipelineId);

const createCheckConnectionAccessInput = (connectionId?: Connection["id"]) =>
  createCheckResourceAccessInput(ACCESS_KIND_CONNECTION, CONNECTION_RESOURCE_ACTIONS, connectionId);

const CHECK_TEAM_ACCESS_INPUT = create(CheckAccessRequestSchema, {
  checks: [createAccessCheck(ACCESS_KIND_MEMBER, Action.CREATE)],
});

const isAllowed = ({ allowed }: CheckAccessResponse, index: number): boolean | undefined =>
  allowed[index];

const getPipelineAccess = (response: CheckAccessResponse) => ({
  canCreate: isAllowed(response, 0),
  canUpdate: isAllowed(response, 1),
  canInvoke: isAllowed(response, 2),
  canDelete: isAllowed(response, 3),
});

const getConnectionAccess = (response: CheckAccessResponse) => ({
  canCreate: isAllowed(response, 0),
  canUpdate: isAllowed(response, 1),
  canDelete: isAllowed(response, 2),
  canUse: isAllowed(response, 3),
});

const getTeamAccess = (
  access: CheckAccessResponse | undefined,
  members: ListMembersResponse | undefined,
) => {
  if (!access) {
    return { canManage: undefined, isEnforced: undefined };
  }
  return {
    canManage: access.enforced ? isAllowed(access, 0) : members?.canManage,
    isEnforced: access.enforced,
  };
};

export const usePipelineAccess = ({
  pipelineId,
  transport,
}: {
  pipelineId?: Pipeline["id"];
  transport?: Transport;
} = {}) => {
  const { data } = useQuery(
    IngestionService.method.checkAccess,
    createCheckPipelineAccessInput(pipelineId),
    { transport },
  );
  return getPipelineAccess(data ?? UNKNOWN_ACCESS_RESPONSE);
};

export const usePrefetchPipelineAccess = (pipelineId?: Pipeline["id"]) => {
  const transport = useTransport();
  usePrefetchQuery(
    createQueryOptions(
      IngestionService.method.checkAccess,
      createCheckPipelineAccessInput(pipelineId),
      { transport },
    ),
  );
};

export const useSuspensePipelineAccess = (pipelineId?: Pipeline["id"]) => {
  const { data } = useSuspenseQuery(
    IngestionService.method.checkAccess,
    createCheckPipelineAccessInput(pipelineId),
  );
  return getPipelineAccess(data);
};

export const useConnectionAccess = ({
  connectionId,
  transport,
}: {
  connectionId?: Connection["id"];
  transport?: Transport;
} = {}) => {
  const { data } = useQuery(
    IngestionService.method.checkAccess,
    createCheckConnectionAccessInput(connectionId),
    { transport },
  );
  return getConnectionAccess(data ?? UNKNOWN_ACCESS_RESPONSE);
};

export const usePrefetchConnectionAccess = (connectionId?: Connection["id"]) => {
  const transport = useTransport();
  usePrefetchQuery(
    createQueryOptions(
      IngestionService.method.checkAccess,
      createCheckConnectionAccessInput(connectionId),
      { transport },
    ),
  );
};

export const useSuspenseConnectionAccess = (connectionId?: Connection["id"]) => {
  const { data } = useSuspenseQuery(
    IngestionService.method.checkAccess,
    createCheckConnectionAccessInput(connectionId),
  );
  return getConnectionAccess(data);
};

export const useTeamAccess = ({ enabled = true }: { enabled?: boolean } = {}) => {
  const { data: access } = useQuery(IngestionService.method.checkAccess, CHECK_TEAM_ACCESS_INPUT, {
    enabled,
  });
  const { data: members } = useQuery(AuthService.method.listMembers, {}, { enabled });
  return getTeamAccess(access, members);
};

export const useSuspenseTeamAccess = () => {
  const transport = useTransport();
  const [{ data: access }, { data: members }] = useSuspenseQueries({
    queries: [
      createQueryOptions(IngestionService.method.checkAccess, CHECK_TEAM_ACCESS_INPUT, {
        transport,
      }),
      createQueryOptions(AuthService.method.listMembers, {}, { transport }),
    ],
  });
  return getTeamAccess(access, members);
};
