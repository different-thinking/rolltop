// File overview: What a failed send means for the message.

import { ApiError } from "../../api";
import type { MailFailure } from "../../lib/mailOutbox";
import { isNetworkError } from "../../lib/offline";

/** sendUnanswered is a send nobody answered: the browser could not deliver it, or
 * a gateway spoke for a server it could not reach. The server may still have
 * received it, which is what the name every send carries is for. */
export function sendUnanswered(err: unknown): boolean {
  return isNetworkError(err) || (err instanceof ApiError && [502, 503, 504].includes(err.status));
}

/** sendUnconfirmed is the server saying that the connection to the mail server
 * broke off at the one moment nobody can tell whether the message arrived. */
export function sendUnconfirmed(err: unknown): boolean {
  return err instanceof ApiError && err.payload.code === "send_unconfirmed";
}

/** mailFailure sorts a failed attempt out of the outbox. A session that ran out,
 * a restarting server, a rate limit and an outgoing server that is down say
 * nothing about the message, so it keeps waiting; anything else is an answer to
 * it. */
export function mailFailure(err: unknown): MailFailure {
  if (sendUnconfirmed(err)) return "unconfirmed";
  if (err instanceof ApiError && err.payload.code === "send_deferred") return "deferred";
  if (sendUnanswered(err)) return "undelivered";
  if (err instanceof ApiError && (err.status >= 500 || [401, 403, 408, 429].includes(err.status))) return "undelivered";
  return "refused";
}
