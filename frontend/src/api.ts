// File overview: Typed browser API client. It centralizes JSON parsing, CSRF-bearing writes,
// ETag-aware GET caching, multipart compose uploads, and endpoint shapes used by views.

import type {
  Account,
  AccountPurgeEstimate,
  Activity,
  Bootstrap,
  CalendarEvent,
  CalendarEventInput,
  CalendarImportInput,
  CalendarImportStatus,
  CalendarSummary,
  Shipment,
  Trip,
  Invoice,
  Contact,
  ContactAutocomplete,
  ConversationListPage,
  DatabaseOverview,
  DuplicateCopyReport,
  DuplicateScanResult,
  ComposeAttachmentUpload,
  ComposeForm,
  ComposeIdentity,
  Conversation,
  FolderProgress,
  MailListResponse,
  Mailbox,
  MailIdentity,
  MessageSnooze,
  MessageCalendar,
  MessageCalendarReplyResult,
  MessageOriginalSource,
  PluginSetting,
  RetentionSettings,
  SMTPAccount,
  SMTPLogSession,
  SMTPTestResult,
  ScopeMoveResponse,
  SearchExplanation,
  SecurityState,
  SearchIndexReport,
  SearchListResponse,
  SearchRebuildBlock,
  ServerLogLine,
  StorageStats,
  SwipePreferences,
  SyncFolder,
  SyncRun,
  SyncRunLiveDetail,
  ThreadMessage,
  User,
  CalendarReminderFeed
} from "./types";
import { clearMailSnapshots, clearOtherMailSnapshots, forgetMessagesInSnapshots, loadMailSnapshot, saveMailSnapshot } from "./lib/mailSnapshot";
import { clearFiledMessages, clearOtherFiledMessages, filedMessageIDs, filterFiledConversations, releaseAnsweredFilings, setFiledMessagesUser } from "./lib/filedMessages";
import { clearOtherMailSortOrders, defaultMailSortOrder, defaultSearchSortOrder } from "./lib/mailSort";
import type { MailSortOrder, SearchSortOrder } from "./lib/mailSort";
import type { MailView } from "./lib/routes";
import { clearOtherSidebarState } from "./lib/sidebarLocal";
import { createMoveBatcher, deliverRequest } from "./lib/deliver";
import { forgetOfflineShell, isNetworkError, reportRequestOutcome, serverReachable } from "./lib/offline";
import {
  clearOfflineMail, clearOfflineUser,
  clearOtherOfflineUsers,
  deleteOfflineEntries,
  listOfflineEntries,
  loadOfflineEntry,
  saveOfflineEntry
} from "./lib/offlineStore";
import { forgetComposeRecoveries, retainComposeUser } from "./lib/composeLocal";
import { newRequestID } from "./lib/requestID";

/** Error thrown for non-2xx API responses after the JSON error payload is decoded. */
export class ApiError extends Error {
  status: number;

  /** payload is the decoded response body. A few failures carry data the caller
   * needs -- a rejected contact edit answers with the version that won -- and
   * without this the only way to get it would be to re-fetch. */
  payload: Record<string, unknown>;

  constructor(status: number, message: string, payload: Record<string, unknown> = {}) {
    super(message);
    this.status = status;
    this.payload = payload;
  }
}

/**
 * nonAPIErrorMessage names a failure whose body did not parse as the JSON every
 * Rolltop route answers with. Something in front of the app answered instead --
 * a proxy, the hosting platform, a gateway that timed out -- or the answer was
 * cut off on the way. The body is then a whole HTML document or a fragment of a
 * payload, which a toast used to print verbatim: a screenful of markup instead
 * of a reason. The status the response really carried is the one thing every
 * such failure has, so it is always said; what is added to it is whatever
 * sentence the body actually holds, and nothing when it holds none.
 */
function nonAPIErrorMessage(res: Response, body: string): string {
  // The reason phrase is read once and defended once. It is a string per the
  // Fetch specification, but not in every stand-in for a Response, and a helper
  // that only runs when something has already failed must not be what throws.
  const statusText = (res.statusText || "").trim();
  const status = statusText ? `${res.status} ${statusText}` : String(res.status);
  const trimmed = body.trim();
  if (!trimmed) return status;
  if (trimmed.startsWith("<")) {
    const title = /<title[^>]*>([\s\S]*?)<\/title>/i.exec(trimmed)?.[1]?.trim();
    return `${status}: ${title || "the server did not answer with a Rolltop response."}`;
  }
  // A body that begins as JSON and does not parse is a payload the connection
  // cut short, so there is no sentence in it to quote -- only the fragment that
  // got through, which is what the raw dump used to be.
  if (trimmed.startsWith("{") || trimmed.startsWith("[")) {
    return `${status}: the server's answer was cut short.`;
  }
  const firstLine = trimmed.split("\n", 1)[0].trim();
  // A plain-text body that only repeats the status ("Bad Gateway") would
  // otherwise be said twice in one sentence.
  if (statusText && firstLine.toLowerCase() === statusText.toLowerCase()) return status;
  const excerpt = firstLine.length > 200 ? `${firstLine.slice(0, 200)}…` : firstLine;
  return `${status}: ${excerpt}`;
}

// onUnauthorized is the one place the app learns that the server rejected the
// session (HTTP 401) on a request. Without it an expired session surfaces only
// as a generic error toast on whichever call happened to run, leaving the user
// stranded on a screen the app can no longer talk to. The registered handler is
// expected to be idempotent and to no-op when nobody is signed in, so the 401 a
// failed sign-in attempt returns does not trip it.
let onUnauthorized: (() => void) | null = null;
export function setUnauthorizedHandler(handler: (() => void) | null): void {
  onUnauthorized = handler;
}

// All API helpers flow through parse so callers see typed payloads on success
// and a consistent ApiError on backend validation/session failures.
async function parse<T>(res: Response): Promise<T> {
  // Notify centrally before anything else: every 401 means the session is no
  // longer accepted, whatever the body turns out to be.
  if (res.status === 401) onUnauthorized?.();
  const text = await res.text();
  let data: Record<string, unknown> = {};
  if (text) {
    try {
      data = JSON.parse(text);
    } catch (err) {
      if (!res.ok) {
        throw new ApiError(res.status, nonAPIErrorMessage(res, text));
      }
      throw err;
    }
  }
  if (!res.ok) {
    throw new ApiError(res.status, typeof data.error === "string" ? data.error : res.statusText, data);
  }
  return data as T;
}

type SnoozeListResponse = MailListResponse & { snoozes: MessageSnooze[] };

// A send that SMTP accepted but that could not be filed locally answers ok with
// a warning rather than an error: the mail is gone and retrying would duplicate
// it. The field is optional and must stay read by the caller -- dropping it is
// how a missing Sent copy becomes silent.
export type ComposeSendResult = {
  ok: boolean;
  message_id?: number;
  sent?: boolean;
  warning?: string;
  archived_mailbox?: string;
};

// getCacheMaxEntries bounds the ETag revalidation cache. It used to grow with
// every distinct URL a session ever fetched and was never trimmed, so a long
// session (or one that paged through a large mailbox) accumulated entries for
// the whole run. A cap with least-recently-used eviction keeps the working set
// — the pages and messages in play — while dropping the long tail; an evicted
// entry simply revalidates from the server on its next fetch.
const getCacheMaxEntries = 200;
// getCache is an insertion-ordered LRU: cacheGet moves a hit to the most-recent
// end, and cacheSet evicts from the least-recent front once the cap is passed.
// Reach for cacheGet/cacheSet rather than the raw map so that ordering holds;
// direct delete/keys stay fine, they do not disturb it.
const getCache = new Map<string, { etag: string; data: unknown }>();
const getInflight = new Map<string, Promise<unknown>>();
const mailCacheEpochs = new Map<number, number>();
// getCacheGeneration is bumped on every actual user switch. A GET that was
// already in flight when the switch happened captures the generation at its
// start and refuses to write its result into the cache once the generation has
// moved on, so a previous user's response cannot repopulate a purged key.
let getCacheGeneration = 0;
// The signed-in user, so callers that only hold message ids - a list row, an
// open message - can still reach this user's cached pages and filings. It also
// tells retainMailCacheForUser an actual user switch from the frequent same-user
// bootstrap refresh.
let activeMailUserID = 0;

function cacheGet(key: string): { etag: string; data: unknown } | undefined {
  const entry = getCache.get(key);
  if (entry) {
    getCache.delete(key);
    getCache.set(key, entry);
  }
  return entry;
}

function cacheSet(key: string, value: { etag: string; data: unknown }): void {
  getCache.delete(key);
  getCache.set(key, value);
  while (getCache.size > getCacheMaxEntries) {
    const oldest = getCache.keys().next().value;
    if (oldest === undefined) break;
    getCache.delete(oldest);
  }
}
// requestID names one decision of the reader's, however often it has to be sent.
// The server answers a repeat with what the first request got (answerOnce in
// backend/web/repeated_request.go).
type MutationRequestOptions = { keepalive?: boolean; requestID?: string };

function requestIDHeader(options: MutationRequestOptions): Record<string, string> {
  return options.requestID ? { "X-Rolltop-Request": options.requestID } : {};
}

// Every request passes through here so the app's idea of its connection is
// the verdict of the request it last made (`lib/offline.ts`), not only the
// browser's flag. A rejection is the browser never getting an answer; an HTTP
// failure of any status is an answer and says the server is there.
async function trackedFetch(url: string, init: RequestInit): Promise<Response> {
  try {
    const res = await fetch(url, init);
    reportRequestOutcome(null);
    return res;
  } catch (err) {
    reportRequestOutcome(err);
    throw err;
  }
}

async function fetchGET(url: string, init: RequestInit): Promise<Response> {
  try {
    return await trackedFetch(url, init);
  } catch (err) {
    await new Promise((resolve) => window.setTimeout(resolve, 250));
    try {
      return await trackedFetch(url, init);
    } catch {
      throw err;
    }
  }
}

/**
 * GET JSON with lightweight ETag revalidation. Callers can supply an explicit
 * scope key when the same URL may return data for different authenticated users.
 */
export async function getJSON<T>(url: string, cacheKey = url): Promise<T> {
  const inflight = getInflight.get(cacheKey);
  if (inflight) return inflight as Promise<T>;

  const request = (async () => {
    const generation = getCacheGeneration;
    const headers: Record<string, string> = { Accept: "application/json" };
    const cached = cacheGet(cacheKey);
    if (cached?.etag) headers["If-None-Match"] = cached.etag;
    const res = await fetchGET(url, { headers });
    if (res.status === 304 && cached) return cached.data as T;
    const data = await parse<T>(res);
    const etag = res.headers.get("ETag") || "";
    // Drop the write if the signed-in user changed while this request was in
    // flight: its result belongs to the previous user and must not repopulate a
    // key retainMailCacheForUser just purged. The caller still receives its own
    // data; only the shared cache is protected.
    if (generation === getCacheGeneration) {
      if (etag) cacheSet(cacheKey, { etag, data });
      else getCache.delete(cacheKey);
    }
    return data;
  })();

  getInflight.set(cacheKey, request);
  try {
    return await request;
  } finally {
    if (getInflight.get(cacheKey) === request) getInflight.delete(cacheKey);
  }
}

/** POST JSON to a mutating endpoint with the current CSRF token. */
export async function postJSON<T>(url: string, csrf: string, body: unknown = {}, options: MutationRequestOptions = {}): Promise<T> {
  return parse<T>(
    await trackedFetch(url, {
      method: "POST",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/json",
        "X-CSRF-Token": csrf,
        ...requestIDHeader(options)
      },
      body: JSON.stringify(body),
      ...(options.keepalive ? { keepalive: true } : {})
    })
  );
}

/** PUT JSON to a mutating endpoint with the current CSRF token. */
export async function putJSON<T>(url: string, csrf: string, body: unknown = {}, options: MutationRequestOptions = {}): Promise<T> {
  return parse<T>(
    await trackedFetch(url, {
      method: "PUT",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/json",
        "X-CSRF-Token": csrf,
        ...requestIDHeader(options)
      },
      body: JSON.stringify(body),
      ...(options.keepalive ? { keepalive: true } : {})
    })
  );
}

/** DELETE JSON from a mutating endpoint with the current CSRF token. */
export async function deleteJSON<T>(url: string, csrf: string, options: MutationRequestOptions = {}): Promise<T> {
  return parse<T>(
    await trackedFetch(url, {
      method: "DELETE",
      headers: {
        Accept: "application/json",
        "X-CSRF-Token": csrf,
        ...requestIDHeader(options)
      },
      ...(options.keepalive ? { keepalive: true } : {})
    })
  );
}

// The backend caps bulk message endpoints at 1000 IDs per request. Larger
// batches are split here and dispatched together so every caller inherits the
// limit, and so background (keepalive) commits hand all requests to the
// browser before the page can unload.
export const bulkMessageIDLimit = 1000;

// The backend moves up to this many messages while the request waits and answers
// for them. A larger selection becomes a background run, which reports one result
// for everything in it.
export const inlineMoveMessageLimit = 5;

function chunkMessageIDs(ids: number[]): number[][] {
  if (ids.length <= bulkMessageIDLimit) return [ids];
  const chunks: number[][] = [];
  for (let start = 0; start < ids.length; start += bulkMessageIDLimit) {
    chunks.push(ids.slice(start, start + bulkMessageIDLimit));
  }
  return chunks;
}

// deliverMutation is `deliverRequest` for a mutation that may be a background
// commit. Keepalive belongs to the first attempt alone: a later one is made with
// the app on screen, where the browser's keepalive quota is only a second reason
// to be refused.
function deliverMutation<T>(options: MutationRequestOptions | undefined, send: (options: MutationRequestOptions, first: boolean) => Promise<T>): Promise<T> {
  const requestID = newRequestID();
  return deliverRequest((first) => send({ keepalive: Boolean(options?.keepalive) && first, requestID }, first));
}

type BulkMoveResult = { ok: boolean; queued: boolean; moved?: number; run_id?: number; run_ids: number[]; mailbox: string };

async function sendBulkMove(csrf: string, ids: number[], mailboxID: number, options?: MutationRequestOptions): Promise<BulkMoveResult> {
  const results = await Promise.all(chunkMessageIDs(ids).map((chunk) =>
    deliverMutation(options, (sending) =>
      postJSON<{ ok: boolean; queued: boolean; moved?: number; run_id?: number; mailbox: string }>("/api/messages/bulk-move", csrf, {
        message_ids: chunk,
        mailbox_id: mailboxID
      }, sending))));
  // run_ids collects every background run this move started, so a caller that
  // hides the moved rows can wait for all of them, not just the last answer.
  return results.reduce<BulkMoveResult>((merged, data) => ({
    ok: merged.ok && data.ok,
    queued: merged.queued || data.queued,
    moved: (merged.moved || 0) + (data.moved || 0),
    run_id: data.run_id ?? merged.run_id,
    run_ids: data.run_id ? [...merged.run_ids, data.run_id] : merged.run_ids,
    mailbox: data.mailbox || merged.mailbox
  }), { ok: true, queued: false, moved: 0, run_ids: [], mailbox: "" });
}

// Joined up to what the server moves inline: past that the joined messages would
// become one background run, and one of them failing would fail the run for all.
const moveInBackground = createMoveBatcher(
  (csrf, ids, mailboxID) => sendBulkMove(csrf, ids, mailboxID, { keepalive: true }),
  inlineMoveMessageLimit,
  refusedByMoving
);

// refusedByMoving reports a refusal that can be about one of the messages: the
// mail server's, or a selection the route would not take. Both carry Rolltop's
// own error text, which a gateway answering 502 in its place does not.
function refusedByMoving(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 502 || err.status === 400) && typeof err.payload.error === "string";
}

type ScopeSelection = { mailboxID: number; query: string; view?: MailView; before?: string };

// deliverScopeMove sends a move of everything a filter matches. The server
// resolves the filter when the request arrives, so one sent again - minutes or
// hours after the reader decided - is held to the mail there was at that moment.
function deliverScopeMove(url: string, csrf: string, scope: ScopeSelection): Promise<ScopeMoveResponse> {
  const decidedAt = new Date().toISOString();
  return deliverMutation(undefined, (sending, first) =>
    postJSON<ScopeMoveResponse>(url, csrf, {
      scope_mailbox_id: scope.mailboxID,
      scope_query: scope.query,
      scope_view: scope.view || "",
      before: scope.before || (first ? "" : decidedAt)
    }, sending));
}

/** DELETE JSON with a request body for endpoints keyed by payload rather than path. */
export async function deleteJSONBody<T>(url: string, csrf: string, body: unknown = {}): Promise<T> {
  return parse<T>(
    await trackedFetch(url, {
      method: "DELETE",
      headers: {
        Accept: "application/json",
        "Content-Type": "application/json",
        "X-CSRF-Token": csrf
      },
      body: JSON.stringify(body)
    })
  );
}

/** POST multipart form data without forcing a Content-Type boundary. */
export async function postForm<T>(url: string, csrf: string, body: FormData, options: MutationRequestOptions = {}): Promise<T> {
  return parse<T>(
    await trackedFetch(url, {
      method: "POST",
      headers: {
        Accept: "application/json",
        "X-CSRF-Token": csrf,
        ...requestIDHeader(options)
      },
      body
    })
  );
}

function composeSendPayload(form: ComposeForm): ComposeForm {
  const { available_attachments: _availableAttachments, forward_attachment: _forwardAttachment, ...payload } = form;
  return payload;
}

// The default order stays off the URL so warmed first pages, service caches, and
// clients that never touch sorting all keep asking for the same address.
function mailListURL(mailboxID: string | null, page: number, order: MailSortOrder = defaultMailSortOrder, view: MailView = "") {
  const q = new URLSearchParams({ page: String(page) });
  if (mailboxID) q.set("mailbox", mailboxID);
  else if (view) q.set("view", view);
  if (order !== defaultMailSortOrder) q.set("sort", order);
  return `/api/mail?${q}`;
}

function mailCacheEpoch(userID: number) {
  const current = mailCacheEpochs.get(userID);
  if (current !== undefined) return current;
  mailCacheEpochs.set(userID, 0);
  return 0;
}

function mailListCacheKey(userID: number, mailboxID: string | null, page: number, order: MailSortOrder, view: MailView, epoch = mailCacheEpoch(userID)) {
  return `user:${userID}:mail-epoch:${epoch}:${mailListURL(mailboxID, page, order, view)}`;
}

// Best match is the default and stays off the URL with it, so a client that
// never touches the order keeps asking for the address it always has.
function searchListURL(query: string, page: number, order: SearchSortOrder = defaultSearchSortOrder) {
  const q = new URLSearchParams({ q: query, page: String(page) });
  if (order !== defaultSearchSortOrder) q.set("sort", order);
  return `/api/search?${q}`;
}

function messageURL(id: string | number, showImages: boolean, highlightQuery = "") {
  const params = new URLSearchParams();
  if (showImages) params.set("images", "1");
  if (highlightQuery.trim()) params.set("q", highlightQuery.trim());
  const q = params.toString() ? `?${params}` : "";
  return `/api/messages/${id}${q}`;
}

function prefetchJSON<T>(url: string, cacheKey = url) {
  void getJSON<T>(url, cacheKey).catch(() => undefined);
}

function cachedJSON<T>(cacheKey: string): T | null {
  const cached = cacheGet(cacheKey);
  return cached ? cached.data as T : null;
}

function cachedMail(userID: number, mailboxID: string | null, page: number, order: MailSortOrder = defaultMailSortOrder, view: MailView = ""): MailListResponse | null {
  const key = mailListCacheKey(userID, mailboxID, page, order, view);
  const cached = cachedJSON<MailListResponse>(key);
  // Named views keep no localStorage snapshot: snapshot keys only name
  // mailbox/all pages, and an All Mail page painting into one of them would
  // show exactly the rows that view exists to leave out.
  const stored = cached || (view ? null : loadMailSnapshot(userID, mailboxID, page, order));
  return stored && withoutFiledConversations(stored);
}

// withoutFiledConversations is applied to every list page this module hands
// back, from the network or from either cache. A page the reader filed mail out
// of is stale in exactly one way, and it is the way that puts deleted mail back
// on screen; the filing itself decides when the row is due again.
function withoutFiledConversations<T extends ConversationListPage>(page: T): T {
  const conversations = filterFiledConversations(page.conversations);
  return conversations.length === page.conversations.length ? page : { ...page, conversations };
}

// answeredFiledConversations is that plus letting go of the records these rows
// have answered - a message drawn where it was filed to, or anywhere other than
// the folder it left. Only the network paths do it: `cachedMail` is read while
// a view renders, and releasing a record writes to `localStorage`.
function answeredFiledConversations<T extends ConversationListPage>(page: T): T {
  releaseAnsweredFilings(page.conversations);
  return withoutFiledConversations(page);
}

async function loadMail(userID: number, mailboxID: string | null, page: number, order: MailSortOrder = defaultMailSortOrder, view: MailView = ""): Promise<MailListResponse> {
  const url = mailListURL(mailboxID, page, order, view);
  const epoch = mailCacheEpoch(userID);
  const key = mailListCacheKey(userID, mailboxID, page, order, view, epoch);
  // Filed rows come off the page before it is stored, not only before it is
  // handed back: a snapshot written with them outlives the filing that hides
  // them, and would paint deleted mail again once the filing expired.
  const data = answeredFiledConversations(await getJSON<MailListResponse>(url, key));
  if (mailCacheEpoch(userID) !== epoch) {
    getCache.delete(key);
    return data;
  }
  if (!view) saveMailSnapshot(userID, mailboxID, page, data, order);
  return data;
}

function prefetchMail(userID: number, mailboxID: string | null, page: number, order: MailSortOrder = defaultMailSortOrder, view: MailView = "") {
  void loadMail(userID, mailboxID, page, order, view).catch(() => undefined);
}

function clearMailCache(userID: number) {
  mailCacheEpochs.set(userID, mailCacheEpoch(userID) + 1);
  const prefix = `user:${userID}:mail-epoch:`;
  for (const key of getCache.keys()) {
    if (key.startsWith(prefix)) getCache.delete(key);
  }
  clearMailSnapshots(userID);
}

/**
 * forgetUserMail drops everything this browser holds about one user's mail, for
 * a sign-out. Filings go with it - they are the reader's own pending decisions
 * and belong to their session - which is why `clearMailCache` leaves them
 * alone: a dropped cache is a page this browser can no longer trust, and mail
 * the reader deleted a moment ago is not made undeleted by that.
 */
function forgetUserMail(userID: number) {
  clearMailCache(userID);
  clearFiledMessages(userID);
  // The offline copies and the shell the service worker keeps for starting
  // offline both carry this user's mail; a sign-out takes them with it. The
  // active user is dropped at the same moment, so a request still in flight
  // answers to nobody and saves nothing - the bootstrap refresh that follows
  // would do it a moment later, and a moment is enough for an answer to land.
  if (activeMailUserID === userID) activeMailUserID = 0;
  void clearOfflineUser(userID);
  forgetComposeRecoveries(userID);
  forgetOfflineShell();
}

function retainMailCacheForUser(userID: number) {
  const switchedUser = activeMailUserID !== userID;
  activeMailUserID = userID;
  setFiledMessagesUser(userID);
  clearOtherFiledMessages(userID);
  // Only when the signed-in user changes, which for a browser session means
  // once. This walks every stored page and re-encodes the ones it rewrites, and
  // it is reached from `refreshBootstrap` - the chrome refresh that also runs
  // on every message open - so doing it per call spent that on the main thread
  // over and over for an answer that cannot have changed. The rewrite exists so
  // that mail filed away in an earlier session is out of the stored pages before
  // its record expires; the read path filters the rest.
  if (switchedUser) {
    forgetFiledMessages();
    // Only a real sign-in. A sign-out arrives here as 0, and clearing "every
    // other user" then would take the calendar outbox clearOfflineUser just
    // kept for the user who signed out.
    if (userID > 0) {
      void clearOtherOfflineUsers(userID);
      retainComposeUser(userID);
    }
  }
  // The server answered that nobody is signed in: the session ran out, or it
  // was ended from another device - which is how a lost one is locked out, so
  // the mail saved here goes the way it goes at a sign-out. What the reader was
  // writing stays, because a session that ran out mid-sentence looks the same.
  if (userID <= 0) {
    void clearOfflineMail();
    forgetOfflineShell();
  }
  for (const cachedUserID of mailCacheEpochs.keys()) {
    if (cachedUserID !== userID) clearMailCache(cachedUserID);
  }
  for (const key of getCache.keys()) {
    const match = key.match(/^user:(\d+):mail-epoch:/);
    if (match && Number(match[1]) !== userID) getCache.delete(key);
  }
  // On an actual change of signed-in user — a switch, or a logout where userID
  // arrives as 0 — drop every entry not scoped to a user. Those are keyed by URL
  // alone (bootstrap, contacts, a message body) and can still hold the previous
  // user's data, so carrying them across a switch is both a cross-user leak risk
  // and the other half of this cache's unbounded growth. The common case, a
  // same-user bootstrap refresh, leaves them in place. (On the first call the
  // cache is empty, so the purge is a harmless no-op.)
  if (switchedUser) {
    // Bump first so any GET already in flight for the previous user refuses to
    // write its result back after this purge.
    getCacheGeneration++;
    for (const key of getCache.keys()) {
      if (!key.startsWith("user:")) {
        getCache.delete(key);
        getInflight.delete(key);
      }
    }
  }
  clearOtherMailSnapshots(userID);
  clearOtherMailSortOrders(userID);
  clearOtherSidebarState(userID);
}

// --- Offline copies --------------------------------------------------------
//
// What the reader can open while the server cannot be reached is kept in the
// offline store (`lib/offlineStore.ts`), under the signed-in user: the threads
// they opened, the newest threads of the lists they looked at, and the
// calendar weeks around the one they had up. Every read of it is the fallback
// for a request the browser could not deliver (`isNetworkError`), never for one
// the server answered: a 404 or a 500 is the server's word about the message
// and a saved copy must not contradict it.

export type MessageResponse = {
  message: { id: number; account_id: number; subject: string; mailbox_id: number };
  thread: ThreadMessage[];
  compose_from: string;
  from_identities: ComposeIdentity[];
  mailbox_id: number;
  conversation: number;
  snoozed_until?: string;
  /** Set when the thread came out of the offline store rather than from the
   * server: the time the copy was saved. */
  offline_saved_at?: number;
};

async function loadMessage(id: string, showImages: boolean, highlightQuery = ""): Promise<MessageResponse> {
  const userID = activeMailUserID;
  try {
    const data = await getJSON<MessageResponse>(messageURL(id, showImages, highlightQuery));
    // A search opens the thread with its matches marked, which is not the copy
    // to keep: the next open offline would show last week's query highlighted.
    // Still this user's: an answer arriving after a sign-out must not write
    // the signed-out user's mail back into a store that was just cleared.
    if (userID > 0 && activeMailUserID === userID && !highlightQuery.trim()) void saveOfflineEntry(userID, "message", String(id), data);
    return data;
  } catch (err) {
    if (!isNetworkError(err) || userID <= 0) throw err;
    const saved = await loadOfflineEntry<MessageResponse>(userID, "message", String(id));
    if (!saved) throw err;
    return { ...saved.data, offline_saved_at: saved.saved_at };
  }
}

// How many threads one list load warms into the offline store, and how many
// requests that spends at once. The newest page of a list is forty rows at
// most, so one load covers it; two at a time keeps the warm behind the reader's
// own requests on a server that answers one message in tens of milliseconds.
const offlineWarmLimit = 40;
const offlineWarmConcurrency = 2;
let offlineWarmRunning = false;

/**
 * warmOfflineMessages stores the threads behind a page of list rows so they
 * open offline. It asks for each thread with `peek=1`, which renders it
 * without marking it read - the reader has not opened anything. Threads the
 * store already holds are not fetched again; the store's own eviction keeps
 * the set bounded. One warm runs at a time, it stops at the first request the
 * browser could not deliver, and it goes nowhere near the ETag cache: forty
 * thread payloads would push every list page the reader is using out of it.
 */
async function warmOfflineMessages(messageIDs: number[]): Promise<void> {
  const userID = activeMailUserID;
  if (userID <= 0 || offlineWarmRunning || !serverReachable()) return;
  offlineWarmRunning = true;
  try {
    const stored = new Set((await listOfflineEntries(userID, "message")).map((entry) => entry.name));
    const pending = messageIDs
      .filter((id, index) => Number.isInteger(id) && id > 0 && messageIDs.indexOf(id) === index && !stored.has(String(id)))
      .slice(0, offlineWarmLimit);
    let next = 0;
    const worker = async () => {
      while (next < pending.length && serverReachable() && activeMailUserID === userID) {
        const id = pending[next];
        next += 1;
        try {
          const res = await fetchGET(`/api/messages/${id}?peek=1`, { headers: { Accept: "application/json" } });
          const data = await parse<MessageResponse>(res);
          if (activeMailUserID === userID) await saveOfflineEntry(userID, "message", String(id), data);
        } catch {
          // A thread the server refused is skipped; a connection that went away
          // ends the warm through serverReachable on the next turn.
        }
      }
    };
    await Promise.all(Array.from({ length: offlineWarmConcurrency }, worker));
  } finally {
    offlineWarmRunning = false;
  }
}

function calendarEventsURL(from: Date, to: Date) {
  return `/api/calendar/events?${new URLSearchParams({ from: from.toISOString(), to: to.toISOString() })}`;
}

function calendarRangeName(from: Date, to: Date) {
  return `${from.toISOString()}|${to.toISOString()}`;
}

function parseCalendarRangeName(name: string): { from: number; to: number } | null {
  const [from, to] = name.split("|");
  const fromMS = Date.parse(from || "");
  const toMS = Date.parse(to || "");
  if (!Number.isFinite(fromMS) || !Number.isFinite(toMS) || toMS <= fromMS) return null;
  return { from: fromMS, to: toMS };
}

async function loadCalendars(): Promise<{ calendars: CalendarSummary[] }> {
  const userID = activeMailUserID;
  const data = await getJSON<{ calendars: CalendarSummary[] }>("/api/calendar/calendars");
  if (userID > 0 && activeMailUserID === userID) void saveOfflineEntry(userID, "calendars", "list", data);
  return data;
}

async function loadCalendarEvents(from: Date, to: Date): Promise<{ events: CalendarEvent[] }> {
  const userID = activeMailUserID;
  const data = await getJSON<{ events: CalendarEvent[] }>(calendarEventsURL(from, to));
  if (userID > 0 && activeMailUserID === userID) void saveOfflineEntry(userID, "calendar-events", calendarRangeName(from, to), data);
  return data;
}

export type CachedCalendar = { calendars: CalendarSummary[]; events: CalendarEvent[]; saved_at: number };

/**
 * cachedCalendar answers a week from the offline store: the calendar list and
 * the newest stored window that covers the whole range, cut down to the events
 * touching it. A window that covers only part of the week is no answer - a
 * week drawn from it would show Monday's appointments and an empty Friday.
 */
async function cachedCalendar(from: Date, to: Date): Promise<CachedCalendar | null> {
  const userID = activeMailUserID;
  if (userID <= 0) return null;
  const fromMS = from.getTime();
  const toMS = to.getTime();
  const windows = (await listOfflineEntries(userID, "calendar-events"))
    .map((entry) => ({ entry, range: parseCalendarRangeName(entry.name) }))
    .filter((item) => item.range !== null && item.range.from <= fromMS && item.range.to >= toMS)
    .sort((left, right) => right.entry.saved_at - left.entry.saved_at);
  if (windows.length === 0) return null;
  const calendars = await loadOfflineEntry<{ calendars: CalendarSummary[] }>(userID, "calendars", "list");
  for (const { entry } of windows) {
    const stored = await loadOfflineEntry<{ events: CalendarEvent[] }>(userID, "calendar-events", entry.name);
    if (!stored) continue;
    const events = (stored.data.events || []).filter((event) => {
      const start = Date.parse(event.start_at);
      const end = Date.parse(event.end_at);
      return Number.isFinite(start) && Number.isFinite(end) && start < toMS && end > fromMS;
    });
    return { calendars: calendars?.data.calendars || [], events, saved_at: stored.saved_at };
  }
  return null;
}

// The window warmed around the week on screen: four weeks back, eight ahead,
// re-read at most every half hour. Wider than the week because offline a reader
// turns pages; bounded because every event in it travels on each warm.
const calendarWarmBeforeMS = 28 * 24 * 60 * 60 * 1000;
const calendarWarmAfterMS = 56 * 24 * 60 * 60 * 1000;
const calendarWarmIntervalMS = 30 * 60 * 1000;
const calendarWarmedAt = new Map<number, number>();

/** warmOfflineCalendar stores the weeks around `anchor` for reading offline. */
async function warmOfflineCalendar(anchor: Date): Promise<void> {
  const userID = activeMailUserID;
  if (userID <= 0 || !serverReachable()) return;
  const last = calendarWarmedAt.get(userID) || 0;
  if (Date.now() - last < calendarWarmIntervalMS) return;
  calendarWarmedAt.set(userID, Date.now());
  const from = new Date(anchor.getTime() - calendarWarmBeforeMS);
  const to = new Date(anchor.getTime() + calendarWarmAfterMS);
  try {
    const res = await fetchGET(calendarEventsURL(from, to), { headers: { Accept: "application/json" } });
    const data = await parse<{ events: CalendarEvent[] }>(res);
    if (activeMailUserID === userID) await saveOfflineEntry(userID, "calendar-events", calendarRangeName(from, to), data);
  } catch {
    // The week itself was answered; the wider window is tried again next time.
    calendarWarmedAt.delete(userID);
  }
}

/**
 * forgetMessages takes messages out of every list page this browser is holding -
 * the in-memory pages, the prefetched neighbours, the localStorage snapshots -
 * for mail the reader filed away or that the server says it no longer has.
 * Filtering the pages on the way out (`withoutFiledConversations`) is what keeps
 * a filed row off screen; this is what stops the stale copy outliving the
 * filing, so a page whose ETag never changes again cannot bring it back.
 *
 * The rewritten page keeps its data and loses its ETag: a revalidation that
 * answered 304 would otherwise be answered from the copy edited here, which is
 * an answer about mail rather than about the page the server holds.
 */
function forgetMessages(messageIDs: number[]) {
  const gone = new Set(messageIDs.filter((id) => Number.isInteger(id) && id > 0));
  if (gone.size === 0) return;
  for (const [key, entry] of getCache) {
    const data = entry.data as { conversations?: unknown } | null;
    if (!data || !Array.isArray(data.conversations)) continue;
    const conversations = (data.conversations as Conversation[]).filter((conversation) => !gone.has(conversation.message.id));
    if (conversations.length === data.conversations.length) continue;
    getCache.set(key, { etag: "", data: { ...data, conversations } });
  }
  if (activeMailUserID > 0) {
    forgetMessagesInSnapshots(activeMailUserID, Array.from(gone));
    void deleteOfflineEntries(activeMailUserID, "message", Array.from(gone, String));
  }
}

/** forgetFiledMessages drops what is currently filed from the cached pages too. */
function forgetFiledMessages() {
  forgetMessages(filedMessageIDs());
}

// The api object is deliberately explicit rather than generated: it documents
// the route surface used by the current frontend and keeps response shapes close
// to the call sites that depend on them.
export const api = {
  setUnauthorizedHandler,
  bootstrap: () => getJSON<Bootstrap>("/api/bootstrap"),
  setup: (csrf: string, body: { email: string; name: string; password: string }) =>
    postJSON<{ ok: boolean }>("/api/setup", csrf, body),
  login: (csrf: string, body: { email: string; password: string }) => postJSON<{ ok: boolean; second_factor?: boolean }>("/api/login", csrf, body),
  loginSecondFactor: (csrf: string, code: string) => postJSON<{ ok: boolean }>("/api/login/second-factor", csrf, { code }),
  cancelLogin: (csrf: string) => deleteJSON<{ ok: boolean }>("/api/login/second-factor", csrf),
  security: () => getJSON<SecurityState>("/api/profile/security"),
  setupTwoFactor: (csrf: string, password: string) =>
    postJSON<SecurityState>("/api/profile/security/two-factor/setup", csrf, { password }),
  /** Both this and revokeOtherSessions sign every other device out;
   * pushEndpoint names where this one gets its notifications. */
  enableTwoFactor: (csrf: string, code: string, pushEndpoint: string) =>
    postJSON<SecurityState>("/api/profile/security/two-factor/enable", csrf, { code, push_endpoint: pushEndpoint }),
  disableTwoFactor: (csrf: string, password: string, code: string) =>
    postJSON<SecurityState>("/api/profile/security/two-factor/disable", csrf, { password, code }),
  replaceRecoveryCodes: (csrf: string, password: string, code: string) =>
    postJSON<SecurityState>("/api/profile/security/two-factor/recovery-codes", csrf, { password, code }),
  revokeOtherSessions: (csrf: string, pushEndpoint: string) =>
    postJSON<SecurityState>("/api/profile/security/sessions/revoke-others", csrf, { push_endpoint: pushEndpoint }),
  logout: (csrf: string) => postJSON<{ ok: boolean }>("/api/logout", csrf),
  pushVAPIDPublicKey: () => getJSON<{ public_key: string }>("/api/push/vapid-public-key"),
  savePushSubscription: (csrf: string, subscription: unknown) =>
    postJSON<{ ok: boolean; subscription_id: number }>("/api/push/subscription", csrf, subscription),
  deletePushSubscription: (csrf: string, endpoint: string) =>
    deleteJSONBody<{ ok: boolean }>("/api/push/subscription", csrf, { endpoint }),
  mail: loadMail,
  cachedMail,
  prefetchMail,
  clearMailCache,
  forgetUserMail,
  retainMailCacheForUser,
  forgetMessages,
  snoozes: (page: number) => getJSON<SnoozeListResponse>(`/api/snoozes?${new URLSearchParams({ page: String(page) })}`)
    .then(answeredFiledConversations),
  snoozeMessage: (csrf: string, id: number, until: Date, options?: MutationRequestOptions) =>
    deliverMutation(options, async (sending, first): Promise<{ ok: boolean; snoozed: boolean; snooze?: MessageSnooze }> => {
      // The app stayed closed past the time the mail was put off to. It is due
      // back in the list whether or not the first request arrived, and the
      // server would only refuse a time that has passed.
      if (!first && until.getTime() <= Date.now()) return { ok: true, snoozed: false };
      return putJSON(`/api/messages/${id}/snooze`, csrf, { until: until.toISOString() }, sending);
    }),
  unsnoozeMessage: (csrf: string, id: number, options?: MutationRequestOptions) =>
    deliverMutation(options, (sending) =>
      deleteJSON<{ ok: boolean; snoozed: boolean }>(`/api/messages/${id}/snooze`, csrf, sending)),
  search: (query: string, page: number, order: SearchSortOrder = defaultSearchSortOrder) =>
    getJSON<SearchListResponse>(searchListURL(query, page, order))
      .then(answeredFiledConversations),
  prefetchSearch: (query: string, page: number, order: SearchSortOrder = defaultSearchSortOrder) =>
    prefetchJSON<SearchListResponse>(searchListURL(query, page, order)),
  brandIcons: (domains: string[]) => {
    const q = new URLSearchParams();
    domains.slice(0, 40).forEach((domain) => q.append("domain", domain));
    return getJSON<{ icons: Record<string, string> }>(`/api/brand-icons?${q}`);
  },
  message: loadMessage,
  warmOfflineMessages,
  prewarmMessage: (id: string | number) =>
    prefetchJSON(`/api/messages/${id}/prefetch`),
  messageLoadStatus: (id: string) =>
    getJSON<{
      conversation: number;
      imap_fetch_count: number;
      local_blob_count: number;
      indexed_count: number;
      unavailable_count: number;
      source: "imap" | "local_blob" | "local" | "indexed" | "preview" | string;
    }>(`/api/messages/${id}/load-status`),
  messageOriginal: (id: number) => getJSON<MessageOriginalSource>(`/api/messages/${id}/original`),
  messageCalendar: (id: number) => getJSON<MessageCalendar>(`/api/messages/${id}/calendar`),
  /** readCalendarFile reads an .ics of the reader's own; nothing is stored. */
  readCalendarFile: async (csrf: string, file: Blob) =>
    parse<MessageCalendar>(
      await trackedFetch("/api/calendar/file", {
        method: "POST",
        headers: { Accept: "application/json", "Content-Type": "text/calendar", "X-CSRF-Token": csrf },
        body: file
      })
    ),
  /** calendarImport is the import of a whole calendar file the server is running
   * for the reader, or the last one. Not getJSON, which hands out the answer of a
   * question already under way: one from before the start knows no import. */
  calendarImport: async () =>
    parse<{ import: CalendarImportStatus | null }>(
      await fetchGET("/api/calendar/import", { headers: { Accept: "application/json" } })
    ),
  startCalendarImport: (csrf: string, input: CalendarImportInput) =>
    deliverRequest(() => postJSON<{ import: CalendarImportStatus | null }>("/api/calendar/import", csrf, input)),
  stopCalendarImport: (csrf: string, id: string) =>
    postJSON<{ import: CalendarImportStatus | null }>("/api/calendar/import/stop", csrf, { id }),
  dismissCalendarImport: (csrf: string, id: string) =>
    postJSON<{ import: CalendarImportStatus | null }>("/api/calendar/import/dismiss", csrf, { id }),
  messageCalendarReply: (csrf: string, id: number, answer: { event_index: number; uid: string; response: string }) =>
    postJSON<MessageCalendarReplyResult>(`/api/messages/${id}/calendar/reply`, csrf, answer),
  searchExplanation: (id: number, query: string, hitID = 0) => {
    const params = new URLSearchParams();
    params.set("q", query.trim());
    if (hitID > 0) params.set("hit", String(hitID));
    return getJSON<SearchExplanation>(`/api/messages/${id}/search-explanation?${params}`);
  },
  trustImages: (csrf: string, id: number) => postJSON<{ ok: boolean }>(`/api/messages/${id}/images/trust`, csrf),
  unsubscribe: (csrf: string, id: number) =>
    postJSON<{ ok: boolean; already_sent: boolean; sent_at: string }>(`/api/messages/${id}/unsubscribe`, csrf),
  setStarred: (csrf: string, id: number, starred: boolean) =>
    postJSON<{ ok: boolean; message: { id: number; is_starred: boolean } }>(`/api/messages/${id}/star`, csrf, { starred }),
  moveMessage: (csrf: string, id: number, mailboxID: number, options?: MutationRequestOptions) =>
    deliverMutation(options, (sending) =>
      postJSON<{ ok: boolean; mailbox: string }>(`/api/messages/${id}/move`, csrf, { mailbox_id: mailboxID }, sending)),
  // A background commit joins the others leaving with it, so its answer - the
  // moved count and the runs - can cover more messages than this caller's own.
  bulkMoveMessages: (csrf: string, ids: number[], mailboxID: number, options?: MutationRequestOptions) =>
    options?.keepalive ? moveInBackground(csrf, ids, mailboxID) : sendBulkMove(csrf, ids, mailboxID, options),
  // The scope endpoint takes the filter rather than message IDs, so a delete is
  // not limited to the IDs one page happens to have loaded. The server resolves
  // the matches, groups them per account Trash, and answers with the runs it
  // started; progress arrives through the normal sync-run events.
  //
  // The optional cutoff narrows it to the backlog behind the list: with one,
  // this is "delete everything older than", and it is the exact instant the
  // chosen day begins in the reader's own timezone, so the day they name is
  // kept whole wherever they are.
  scopeTrashMessages: (csrf: string, scope: ScopeSelection) =>
    deliverScopeMove("/api/messages/scope-trash", csrf, scope),
  // Archiving by date uses the same scope description plus the cutoff. The
  // cutoff is the exact instant the chosen day begins in the reader's own
  // timezone, so the day they name is kept whole wherever they are.
  scopeArchiveMessages: (csrf: string, scope: ScopeSelection & { before: string }) =>
    deliverScopeMove("/api/messages/scope-archive", csrf, scope),
  // Emptying the Trash is the one action that deletes mail on the IMAP server
  // instead of moving it, so it names a single folder and nothing else.
  emptyTrash: (csrf: string, mailboxID: number) =>
    postJSON<{ ok: boolean; run_id: number; mailbox: string }>("/api/messages/empty-trash", csrf, {
      mailbox_id: mailboxID
    }),
  bulkCopyMessages: async (csrf: string, ids: number[], mailboxID: number) => {
    const results = await Promise.all(chunkMessageIDs(ids).map((chunk) =>
      postJSON<{ ok: boolean; queued: boolean; copied?: number; run_id?: number; mailbox: string }>("/api/messages/bulk-copy", csrf, {
        message_ids: chunk,
        mailbox_id: mailboxID
      })));
    return results.reduce((merged, data) => ({
      ok: merged.ok && data.ok,
      queued: merged.queued || data.queued,
      copied: (merged.copied || 0) + (data.copied || 0),
      run_id: data.run_id ?? merged.run_id,
      mailbox: data.mailbox || merged.mailbox
    }));
  },
  bulkRead: async (csrf: string, ids: number[], read: boolean, options?: MutationRequestOptions) => {
    const results = await Promise.all(chunkMessageIDs(ids).map((chunk) =>
      deliverMutation(options, (sending) =>
        postJSON<{ ok: boolean; updated: number }>("/api/messages/bulk-read", csrf, { ids: chunk, read }, sending))));
    return results.reduce((merged, data) => ({ ok: merged.ok && data.ok, updated: merged.updated + data.updated }));
  },
  compose: (query: string) =>
    getJSON<{ compose: ComposeForm; compose_from: string; from_identities: ComposeIdentity[] }>(`/api/compose${query ? `?${query}` : ""}`),
  // Compose sends pure JSON when possible, then switches to multipart only when
  // there are file bodies. Inline files are represented in the JSON payload by
  // stable form field names and Content-ID metadata.
  //
  // Every send is named, and only an identical message may be sent under the same
  // name again: the server mails a name once, however often it is asked.
  send: (csrf: string, form: ComposeForm, attachments: ComposeAttachmentUpload[], options: { requestID: string }) => {
    const payload = composeSendPayload(form);
    if (attachments.length === 0) {
      return postJSON<ComposeSendResult>("/api/compose", csrf, payload, options);
    }
    const body = new FormData();
    body.append("payload", JSON.stringify({
      ...payload,
      attachments: attachments.map((attachment) => ({
        field: attachment.field,
        filename: attachment.filename,
        content_type: attachment.content_type,
        content_id: attachment.content_id,
        inline: attachment.inline,
        size: attachment.size
      }))
    }));
    attachments.forEach((attachment) => body.append(attachment.field, attachment.file, attachment.filename));
    return postForm<ComposeSendResult>("/api/compose", csrf, body, options);
  },
  saveDraft: (csrf: string, form: ComposeForm, attachments: ComposeAttachmentUpload[] = []) => {
    const payload = composeSendPayload(form);
    if (attachments.length === 0) {
      return postJSON<{ ok: boolean; message_id: number }>("/api/compose/draft", csrf, payload);
    }
    const body = new FormData();
    body.append("payload", JSON.stringify({
      ...payload,
      attachments: attachments.map((attachment) => ({
        field: attachment.field,
        filename: attachment.filename,
        content_type: attachment.content_type,
        content_id: attachment.content_id,
        inline: attachment.inline,
        size: attachment.size
      }))
    }));
    attachments.forEach((attachment) => body.append(attachment.field, attachment.file, attachment.filename));
    return postForm<{ ok: boolean; message_id: number }>("/api/compose/draft", csrf, body);
  },
  // source is "", "all", "local", or "google:<connection id>". It is a server
  // parameter rather than a filter over the answer because the listing is
  // capped, and filtering afterwards would hide contacts the cap already cut.
  contacts: (query = "", source = "") => {
    const params = new URLSearchParams();
    if (query.trim()) params.set("q", query.trim());
    if (source && source !== "all") params.set("source", source);
    const suffix = params.size > 0 ? `?${params}` : "";
    return getJSON<{ contacts: Contact[] }>(`/api/contacts${suffix}`);
  },
  // The holder of one exact address, through the server's normalized column
  // rather than the listing's substring search; the answer is one contact or
  // none.
  contactByEmail: (email: string) => getJSON<{ contacts: Contact[] }>(`/api/contacts?${new URLSearchParams({ email })}`),
  contact: (id: number) => getJSON<{ contact: Contact }>(`/api/contacts/${id}`),
  contactAutocomplete: (query: string) =>
    getJSON<{ contacts: ContactAutocomplete[] }>(`/api/contacts/autocomplete?${new URLSearchParams({ q: query })}`),
  createContact: (csrf: string, contact: Contact) => postJSON<{ contact: Contact }>("/api/contacts", csrf, contact),
  updateContact: (csrf: string, contact: Contact) => putJSON<{ contact: Contact }>(`/api/contacts/${contact.id}`, csrf, contact),
  deleteContact: (csrf: string, id: number) => deleteJSON<{ ok: boolean }>(`/api/contacts/${id}`, csrf),
  uploadContactIcon: (csrf: string, id: number, file: File) => {
    const form = new FormData();
    form.append("icon", file);
    return postForm<{ contact: Contact }>(`/api/contacts/${id}/icon`, csrf, form);
  },
  deleteContactIcon: (csrf: string, id: number) => deleteJSON<{ contact: Contact }>(`/api/contacts/${id}/icon`, csrf),
  importContacts: (csrf: string, file: File) => {
    const form = new FormData();
    form.append("file", file);
    return postForm<{ ok: boolean; imported: number; updated: number; failed: number }>("/api/contacts/import", csrf, form);
  },
  /**
   * setMessageCategory files every message from one sender into a category and
   * keeps future mail from that sender there. It is a correction about the
   * sender, so it deliberately reaches beyond the messages that prompted it.
   * Several messages may be named at once — dropping a multi-row selection onto
   * a category does — and the server files each distinct sender behind them.
   */
  setMessageCategory: (csrf: string, messageIDs: number | number[], category: string) =>
    postJSON<{ category: string; sender: string; senders: string[]; moved: number }>("/api/mail/category", csrf, {
      message_ids: Array.isArray(messageIDs) ? messageIDs : [messageIDs],
      category
    }),
  calendars: loadCalendars,
  /** calendarReminderNotifications reads the reminders that came due after a
   * cursor; with no cursor it answers the current high-water mark and no
   * reminders, which is where a tab that has just opened starts. It is never
   * cached: a feed read is a question about now. */
  calendarReminderNotifications: async (after: number | null) => {
    const url = after === null ? "/api/notifications/calendar-reminders" : `/api/notifications/calendar-reminders?after=${after}`;
    return parse<CalendarReminderFeed>(await fetchGET(url, { headers: { Accept: "application/json" } }));
  },
  cachedCalendar,
  warmOfflineCalendar,
  setCalendarSelected: (csrf: string, id: number, selected: boolean) =>
    putJSON<{ calendar: CalendarSummary }>(`/api/calendar/calendars/${id}`, csrf, { selected }),
  // The second calendar is one per reader; choosing one moves the mark off the
  // calendar that had it.
  setCalendarCopyTarget: (csrf: string, id: number, copyTarget: boolean) =>
    putJSON<{ calendar: CalendarSummary }>(`/api/calendar/calendars/${id}`, csrf, { copy_target: copyTarget }),
  // The busy calendar is one per reader too, and never the second calendar:
  // choosing it for one role takes the other off it. The label is the title
  // its placeholders carry and may be sent alone.
  setCalendarBusyTarget: (csrf: string, id: number, busy: { busy_target?: boolean; busy_label?: string }) =>
    putJSON<{ calendar: CalendarSummary }>(`/api/calendar/calendars/${id}`, csrf, busy),
  // Hiding a calendar from the calendar view also switches it off and stops it
  // being the second calendar; the answer carries all three.
  setCalendarListed: (csrf: string, id: number, listed: boolean) =>
    putJSON<{ calendar: CalendarSummary }>(`/api/calendar/calendars/${id}`, csrf, { listed }),
  // The range is sent as absolute instants; which calendars are drawn is stored
  // server-side, so the client never has to keep a second copy of that choice.
  calendarEvents: loadCalendarEvents,
  // warnings name the copies in other calendars a write could not bring
  // along; the event itself was saved.
  createCalendarEvent: (csrf: string, input: CalendarEventInput) =>
    postJSON<{ event: CalendarEvent; warnings?: string[] }>("/api/calendar/events", csrf, input),
  updateCalendarEvent: (csrf: string, id: number, input: CalendarEventInput) =>
    putJSON<{ event: CalendarEvent; warnings?: string[] }>(`/api/calendar/events/${id}`, csrf, input),
  deleteCalendarEvent: (csrf: string, id: number) =>
    deleteJSON<{ ok: boolean; warnings?: string[] }>(`/api/calendar/events/${id}`, csrf),
  // Sync-now for one connected account. The calendar view offers it because a
  // week that looks empty is the moment a user wants to force a refresh, and
  // the settings page is two navigations away.
  syncGoogleCalendar: (csrf: string, connectionID: number) =>
    postJSON<{ calendars: number; created: number; updated: number; deleted: number }>(
      `/api/google/connections/${connectionID}/calendar/sync`,
      csrf
    ),
  syncMicrosoftCalendar: (csrf: string, connectionID: number) =>
    postJSON<{ calendars: number; created: number; updated: number; deleted: number }>(
      `/api/microsoft/connections/${connectionID}/calendar/sync`,
      csrf
    ),
  respondToCalendarEvent: (csrf: string, id: number, response: string) =>
    postJSON<{ event: CalendarEvent }>(`/api/calendar/events/${id}/respond`, csrf, { response }),
  /** snoozeCalendarReminder puts an event's reminder off to a chosen time;
   * the server reminds again then, through the same notifications. */
  snoozeCalendarReminder: (csrf: string, id: number, remindAt: Date) =>
    postJSON<{ ok: boolean; remind_at: string }>(`/api/calendar/events/${id}/remind`, csrf, { remind_at: remindAt.toISOString() }),
  addSenderContact: (csrf: string, id: number) =>
    postJSON<{ contact: Contact; created: boolean }>(`/api/messages/${id}/contacts/add-sender`, csrf),
  syncStatus: () => getJSON<{ running: boolean; latest: SyncRun | null }>("/api/sync/status"),
  account: () =>
    getJSON<{
      imap_accounts: Account[];
      smtp_accounts: SMTPAccount[];
      identities: MailIdentity[];
      me_contacts: Contact[];
      sync_runs: SyncRun[];
      sync_folders: SyncFolder[];
      storage?: StorageStats;
      notice: string;
      account_needs_password?: boolean;
    }>("/api/account"),
  folderProgress: () => getJSON<{ folders: FolderProgress[] }>("/api/account/folders/progress"),
  storage: () => getJSON<StorageStats>("/api/storage"),
  // Rebuilds the signed-in user's own search index. It takes no user id: this
  // is the reader acting on their own index, and acting on somebody else's is
  // the admin route.
  rebuildOwnSearchIndex: (csrf: string) =>
    postJSON<{
      ok: boolean;
      started_runs: number;
      busy_accounts: number;
      blocked?: SearchRebuildBlock[];
      storage: StorageStats;
    }>("/api/storage/search-index/rebuild", csrf),
  plugins: () => getJSON<{ enabled: string[] }>("/api/plugins"),
  saveProfile: (csrf: string, profile: {
    /** Left out, the address stays as it is. Changing it needs current_password
     * beside it. */
    backup_email?: string;
    current_password?: string;
    date_locale: string;
    date_format: string;
    theme: string;
    search_preset: string;
    search_recency_bias: string;
    search_fuzzy: string;
    search_sender_boost: boolean;
    search_sender_history: string;
    search_contact_boost: string;
    search_attachment_weight: string;
    search_compact_splitting: boolean;
  }) =>
    postJSON<{ user: User }>("/api/profile", csrf, profile),
  saveSwipePreferences: (csrf: string, preferences: SwipePreferences) =>
    postJSON<{ swipe_preferences: SwipePreferences }>("/api/profile/swipes", csrf, preferences),
  retention: () => getJSON<{ retention: RetentionSettings }>("/api/profile/retention"),
  saveRetention: (csrf: string, retention: RetentionSettings) =>
    postJSON<{ retention: RetentionSettings }>("/api/profile/retention", csrf, retention),
  requestPasswordReset: (csrf: string, email: string) =>
    postJSON<{ ok: boolean }>("/api/password-reset/request", csrf, { email }),
  completePasswordReset: (csrf: string, token: string, password: string) =>
    postJSON<{ ok: boolean }>("/api/password-reset/complete", csrf, { token, password }),
  saveIMAPAccount: (csrf: string, account: Record<string, unknown>) =>
    postJSON<{ ok: boolean; account: Account }>("/api/account/imap", csrf, account),
  imapAccountPurgeEstimate: (id: number) =>
    getJSON<AccountPurgeEstimate>(`/api/account/imap/${id}/purge-estimate`),
  deleteIMAPAccount: (csrf: string, id: number, confirm: string) =>
    postJSON<{ ok: boolean; queued: boolean; run_id: number; estimate: AccountPurgeEstimate }>(`/api/account/imap/${id}/delete`, csrf, { confirm }),
  createIMAPFolder: (csrf: string, accountID: number, name: string) =>
    postJSON<{ ok: boolean; mailbox: Mailbox }>(`/api/account/imap/${accountID}/folders`, csrf, { name }),
  saveSMTPAccount: (csrf: string, account: Record<string, unknown>) =>
    postJSON<{ ok: boolean; smtp_account: SMTPAccount }>("/api/account/smtp", csrf, account),
  deleteSMTPAccount: (csrf: string, id: number) =>
    deleteJSON<{ ok: boolean }>(`/api/account/smtp/${id}`, csrf),
  saveMailIdentity: (csrf: string, identity: Record<string, unknown>) =>
    postJSON<{ ok: boolean; identity: MailIdentity; identities: MailIdentity[] }>("/api/account/identities", csrf, identity),
  deleteMailIdentity: (csrf: string, id: number) =>
    deleteJSON<{ ok: boolean; identities: MailIdentity[] }>(`/api/account/identities/${id}`, csrf),
  syncAccount: (csrf: string) => postJSON<{ ok: boolean }>("/api/account/sync", csrf),
  rebuildIMAPAccountSearchIndex: (csrf: string, id: number) =>
    postJSON<{ ok: boolean; queued: boolean; run_id: number }>(`/api/account/imap/${id}/rebuild-search-index`, csrf),
  setFolderMode: (csrf: string, id: number, syncMode: string) =>
    postJSON<{ ok: boolean }>(`/api/account/folders/${id}/mode`, csrf, { sync_mode: syncMode }),
  saveFolderSettings: (csrf: string, id: number, settings: Record<string, unknown>) =>
    postJSON<{ ok: boolean; queued?: boolean; run_id?: number }>(`/api/account/folders/${id}/settings`, csrf, settings),
  syncFolder: (csrf: string, id: number) => postJSON<{ ok: boolean }>(`/api/account/folders/${id}/sync`, csrf),
  rebuildFolderSearchIndex: (csrf: string, id: number) =>
    postJSON<{ ok: boolean; queued: boolean; run_id: number }>(`/api/account/folders/${id}/search-index/rebuild`, csrf),
  purgeFolderSearchIndex: (csrf: string, id: number) =>
    postJSON<{ ok: boolean; queued: boolean; run_id: number }>(`/api/account/folders/${id}/search-index/purge`, csrf),
  purgeFolderLocalReferences: (csrf: string, id: number) =>
    postJSON<{ ok: boolean; queued: boolean; run_id: number }>(`/api/account/folders/${id}/local-references/purge`, csrf),
  // The SMTP tail is read while a send is failing, so it answers without an
  // ETag and every call reaches the server: a revalidated answer would show
  // the attempt before the one the reader just made.
  smtpLog: (accountID = 0, limit = 10) =>
    getJSON<{ sessions: SMTPLogSession[] }>(
      `/api/smtp-log?limit=${limit}${accountID ? `&account_id=${accountID}` : ""}`),
  testSMTPAccount: (csrf: string, id: number) =>
    postJSON<SMTPTestResult>(`/api/account/smtp/${id}/test`, csrf),
  duplicateCopies: () => getJSON<DuplicateCopyReport>("/api/account/duplicates"),
  rescanDuplicateCopies: (csrf: string, after = "") =>
    postJSON<DuplicateScanResult>("/api/account/duplicates/rescan", csrf, { after }),
  trashDuplicateCopies: (csrf: string) =>
    postJSON<{ ok: boolean; queued: boolean; matched: number; skipped: number; queued_messages?: number; truncated: boolean; partial_error?: string }>(
      "/api/account/duplicates/trash", csrf),
  users: () => getJSON<{ users: User[]; password_reset_from_address?: string }>("/api/admin/users"),
  createUser: (csrf: string, body: { email: string; name: string; password: string; is_admin: boolean; current_password: string }) =>
    postJSON<{ ok: boolean }>("/api/admin/users", csrf, body),
  setUserPassword: (csrf: string, id: number, password: string, currentPassword: string) =>
    postJSON<{ ok: boolean }>(`/api/admin/users/${id}/password`, csrf, { password, current_password: currentPassword }),
  resetUserTwoFactor: (csrf: string, id: number, currentPassword: string) =>
    postJSON<{ ok: boolean }>(`/api/admin/users/${id}/two-factor/reset`, csrf, { current_password: currentPassword }),
  deleteUser: (csrf: string, id: number) =>
    deleteJSON<{ ok: boolean }>(`/api/admin/users/${id}`, csrf),
  database: () => getJSON<DatabaseOverview>("/api/admin/database"),
  searchIndex: () => getJSON<SearchIndexReport>("/api/admin/search-index"),
  rebuildSearchIndex: (csrf: string, userID: number) =>
    postJSON<SearchIndexReport>("/api/admin/search-index", csrf, { user_id: userID }),
  // The tail answers without an ETag, so every call reaches the server: a
  // revalidated answer is the one thing this endpoint must never give.
  serverLog: (limit = 200) => getJSON<{ lines: ServerLogLine[] }>(`/api/admin/log?limit=${limit}`),
  savePasswordResetSettings: (csrf: string, fromAddress: string) =>
    postJSON<{ ok: boolean; from_address: string }>("/api/admin/password-reset", csrf, { from_address: fromAddress }),
  adminPlugins: () => getJSON<{ plugins: PluginSetting[] }>("/api/admin/plugins"),
  setAdminPlugin: (csrf: string, id: string, enabled: boolean) =>
    postJSON<{ ok: boolean; plugins: PluginSetting[] }>(`/api/admin/plugins/${encodeURIComponent(id)}`, csrf, { enabled }),
  remoteImageBlocklist: () => getJSON<{ patterns: string[] }>("/api/admin/remote-image-blocklist"),
  saveRemoteImageBlocklist: (csrf: string, patterns: string[]) =>
    postJSON<{ ok: boolean; patterns: string[] }>("/api/admin/remote-image-blocklist", csrf, { patterns }),
  syncRun: (id: string) => getJSON<{ sync_run: SyncRun; live: SyncRunLiveDetail }>(`/api/sync-runs/${id}`),
  cancelSyncRun: (csrf: string, id: number) => postJSON<{ ok: boolean }>(`/api/sync-runs/${id}/cancel`, csrf),
  deleteSyncRun: (csrf: string, id: number) => deleteJSON<{ ok: boolean }>(`/api/sync-runs/${id}`, csrf),
  activity: () => getJSON<Activity>("/api/activity"),
  // The day travels with the request because a parcel list is answered in days
  // and the server has no timezone for a reader; the browser's own day is the
  // only one that puts "arrives today" on the right row.
  deliveries: (day: string) =>
    getJSON<{ shipments: Shipment[] }>(`/api/deliveries?${new URLSearchParams({ day })}`),
  // The header chip asks this and not the list above: it is read on every page
  // and again whenever a sync stores mail, so it must stay one bounded query.
  // What the reader knows that the mail never said: a parcel that arrived
  // without the carrier reporting it, or a number that was never a parcel.
  setShipmentManualStatus: (csrf: string, id: number, manualStatus: "" | "delivered" | "dismissed") =>
    postJSON<{ shipment: Shipment }>(`/api/deliveries/${id}`, csrf, { manual_status: manualStatus }),
  expectedDeliveries: (day: string) =>
    getJSON<{ count: number; carrier_label: string }>(`/api/deliveries/expected?${new URLSearchParams({ day })}`),
  // Tickets the mail carried. The day travels for the parcel list's reason.
  trips: (day: string) => getJSON<{ trips: Trip[] }>(`/api/trips?${new URLSearchParams({ day })}`),
  tripsToAdd: (day: string) =>
    getJSON<{ count: number; title: string }>(`/api/trips/pending?${new URLSearchParams({ day })}`),
  setTripManualStatus: (csrf: string, id: number, manualStatus: "" | "dismissed") =>
    postJSON<{ ok: boolean }>(`/api/trips/${id}`, csrf, { manual_status: manualStatus }),
  // Records the event the reader created from some legs through the event
  // dialog, so the trip shows as in the calendar.
  linkTripToCalendar: (csrf: string, id: number, segmentIDs: number[], eventID: number) =>
    postJSON<{ trip: Trip }>(`/api/trips/${id}/calendar`, csrf, { segment_ids: segmentIDs, event_id: eventID }),
  // The day travels for the same reason it does above. An invoice list differs
  // from a parcel list in what it does with the day, not in who knows it: a
  // parcel stops being today's news tomorrow, an unpaid bill becomes overdue.
  invoices: (day: string) =>
    getJSON<{ invoices: Invoice[] }>(`/api/invoices?${new URLSearchParams({ day })}`),
  dueInvoices: (day: string) =>
    getJSON<{ count: number; chased: number; issuer: string }>(`/api/invoices/due?${new URLSearchParams({ day })}`),
  // What the reader knows that the mail never said: a bill they have paid, a
  // row that was never a bill, and the deadline that was only in a scan.
  setInvoiceManualStatus: (csrf: string, id: number, manualStatus: "" | "paid" | "dismissed") =>
    postJSON<{ invoice: Invoice }>(`/api/invoices/${id}`, csrf, { manual_status: manualStatus }),
  setInvoiceDueDate: (csrf: string, id: number, day: string) =>
    postJSON<{ invoice: Invoice }>(`/api/invoices/${id}`, csrf, { manual_due_date: day }),
  // The reservation key embeds a raw IMAP mailbox name, which may contain any
  // separator a URL scheme could pick, so it travels in the body.
  cancelWorker: (csrf: string, key: string) =>
    postJSON<{ ok: boolean }>("/api/activity/workers/cancel", csrf, { key }),
  clearSyncHistory: (csrf: string) => deleteJSON<{ ok: boolean; removed: number }>("/api/activity/history", csrf)
};
