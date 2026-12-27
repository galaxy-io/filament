import { Code, ConnectError } from "@connectrpc/connect";

import { ACCESS_DENIED_MESSAGE } from "@/constants";

const isAccessDeniedError = (error: unknown) =>
  error instanceof ConnectError && error.code === Code.PermissionDenied;

export const mapAccessDeniedError = (error: unknown) =>
  isAccessDeniedError(error) ? new Error(ACCESS_DENIED_MESSAGE) : error;

export const getErrorMessage = (error: unknown, fallback: string) => {
  if (isAccessDeniedError(error)) return ACCESS_DENIED_MESSAGE;
  if (error instanceof ConnectError) return error.rawMessage;
  return error instanceof Error ? error.message : fallback;
};

export const isNotFoundError = (error: unknown) => ConnectError.from(error).code === Code.NotFound;

export const ignoreNotFoundError = (error: unknown) => {
  if (isNotFoundError(error)) return undefined;
  throw error;
};

export const isUnimplementedError = (error: unknown) =>
  ConnectError.from(error).code === Code.Unimplemented;
