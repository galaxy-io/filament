import { Code, ConnectError } from "@connectrpc/connect";

/** What a person reads when the server refuses a call they are not allowed to make. */
export const ACCESS_DENIED_MESSAGE = "You don't have access to do this. Ask an admin for access.";

/** The server wrote the message for the person, so it shows as written. */
const SERVER_MESSAGE = Symbol("server message");
/** The message describes the server's own trouble, so the caller's fallback shows instead. */
const FALLBACK_MESSAGE = Symbol("fallback message");

/**
 * What each status code shows: the server's words, the caller's fallback, or (a string) the one
 * sentence that code reads as whatever the call was. Typed by `Code`, so a code without a rule
 * does not compile.
 */
const CODE_TO_MESSAGE_MAP: Readonly<
  Record<Code, string | typeof SERVER_MESSAGE | typeof FALLBACK_MESSAGE>
> = {
  [Code.Canceled]: "The request was cancelled.",
  [Code.Unknown]: FALLBACK_MESSAGE,
  [Code.InvalidArgument]: SERVER_MESSAGE,
  [Code.DeadlineExceeded]: "The request timed out. Try again.",
  [Code.NotFound]: SERVER_MESSAGE,
  [Code.AlreadyExists]: SERVER_MESSAGE,
  [Code.PermissionDenied]: ACCESS_DENIED_MESSAGE,
  [Code.ResourceExhausted]: SERVER_MESSAGE,
  [Code.FailedPrecondition]: SERVER_MESSAGE,
  [Code.Aborted]: SERVER_MESSAGE,
  [Code.OutOfRange]: SERVER_MESSAGE,
  [Code.Unimplemented]: "This isn't supported yet.",
  [Code.Internal]: FALLBACK_MESSAGE,
  [Code.Unavailable]: "The service is unavailable. Try again in a moment.",
  [Code.DataLoss]: FALLBACK_MESSAGE,
  [Code.Unauthenticated]: "Your session has expired. Sign in again.",
};

/**
 * The message to show for a failed call. A `ConnectError` follows the rule of its status code: the
 * server's own words, the caller's `fallback`, or the one sentence that code always reads as (a
 * refused call reads `ACCESS_DENIED_MESSAGE`). Any other `Error` shows its `message`. `fallback`
 * shows when there is no message, or the value is not an `Error`.
 */
export const getErrorMessage = (error: unknown, fallback: string) => {
  if (!(error instanceof Error)) return fallback;
  if (!(error instanceof ConnectError)) return error.message || fallback;
  const message = CODE_TO_MESSAGE_MAP[error.code];
  if (message === FALLBACK_MESSAGE) return fallback;
  if (message === SERVER_MESSAGE) return error.rawMessage || fallback;
  return message;
};

/**
 * The error to hand `useConfirm`'s `onError`. The hook shows an error's own message, so it gets one
 * already worded by `getErrorMessage`. An empty message makes the hook show its `errorFallback`.
 */
export const toConfirmError = (error: unknown) => new Error(getErrorMessage(error, ""));

export const isNotFoundError = (error: unknown) => ConnectError.from(error).code === Code.NotFound;

export const ignoreNotFoundError = (error: unknown) => {
  if (isNotFoundError(error)) return undefined;
  throw error;
};

export const isUnimplementedError = (error: unknown) =>
  ConnectError.from(error).code === Code.Unimplemented;
