// File overview: Getting a decision the reader already made to the server when
// the phone cuts the connection. Leaving the app is what commits every action
// still inside its undo window, and it is also what makes a phone suspend the
// page and drop its connections - so those requests are exactly the ones whose
// answer never arrives. The browser reports each of them as a failure the moment
// the reader comes back, although most reached the server and the rest only have
// to be sent again. `deliverRequest` asks again before anybody is told.
//
// Only for requests that mean the same thing when sent twice. A move does: the
// server answers "nothing left to move" for mail an earlier attempt took. A copy
// does not, and neither does a send.

import { isNetworkError } from "./offline";

// Waits between attempts made with the app on screen. The first one also gives
// the radio a moment after the reader returns. Short on purpose: this rides out
// a reconnect, it does not queue for a reader who is really offline - they are
// told, with the connection named, a few seconds later.
const retryDelaysMS = [500, 2000, 5000];

let pending = 0;
const settledListeners = new Set<() => void>();

function pageHidden(): boolean {
  return typeof document !== "undefined" && document.visibilityState === "hidden";
}

function browserOffline(): boolean {
  return typeof navigator !== "undefined" && navigator.onLine === false;
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

/** whenPageVisible resolves at once while the app is on screen, otherwise when
 * the reader returns to it. */
export function whenPageVisible(): Promise<void> {
  if (!pageHidden()) return Promise.resolve();
  return new Promise((resolve) => {
    function check() {
      if (pageHidden()) return;
      document.removeEventListener("visibilitychange", check);
      window.removeEventListener("pageshow", check);
      resolve();
    }
    document.addEventListener("visibilitychange", check);
    window.addEventListener("pageshow", check);
  });
}

// watchForHiding answers whether the page was in the background at any point
// since it was called. The state at the moment a request fails cannot: a page
// frozen mid-request learns of the failure after it is visible again.
function watchForHiding(): () => boolean {
  let hidden = pageHidden();
  if (typeof document === "undefined") return () => hidden;
  const note = () => {
    if (pageHidden()) hidden = true;
  };
  document.addEventListener("visibilitychange", note);
  return () => {
    document.removeEventListener("visibilitychange", note);
    return hidden;
  };
}

/**
 * deliverRequest sends a repeatable request and sends it again while the browser
 * could not deliver it. An attempt the app was in the background for does not
 * count against the reader's connection; the ones made on screen are bounded.
 * Whatever the server answered, a refusal included, is final and is not retried.
 * `send` is told whether this is the first attempt: only that one may still be
 * racing an unload.
 *
 * Without a connection there is nothing to ride out: a request made on screen
 * while the browser knows it is offline fails at once, as it always did. One the
 * app was left during still gets its attempts, because the radio is often a
 * moment behind the reader.
 */
export async function deliverRequest<T>(send: (first: boolean) => Promise<T>): Promise<T> {
  pending += 1;
  try {
    let onScreenFailures = 0;
    let everInterrupted = false;
    for (let first = true; ; first = false) {
      const wasHidden = watchForHiding();
      try {
        const result = await send(first);
        wasHidden();
        return result;
      } catch (err) {
        const interrupted = wasHidden();
        if (!isNetworkError(err)) throw err;
        if (interrupted) everInterrupted = true;
        else onScreenFailures += 1;
        if (!everInterrupted && browserOffline()) throw err;
        if (onScreenFailures > retryDelaysMS.length) throw err;
      }
      await whenPageVisible();
      await sleep(retryDelaysMS[Math.max(0, onScreenFailures - 1)]);
    }
  } finally {
    pending -= 1;
    if (pending === 0) Array.from(settledListeners).forEach((listener) => listener());
  }
}

/** whenDeliveriesSettle resolves once nothing is waiting to be sent again, or
 * after limitMS. A page about to reload itself asks, because a reload forgets
 * whatever had not reached the server yet. */
export function whenDeliveriesSettle(limitMS: number): Promise<void> {
  if (pending === 0) return Promise.resolve();
  return new Promise((resolve) => {
    const done = () => {
      settledListeners.delete(check);
      clearTimeout(timer);
      resolve();
    };
    // A conversation is moved one request after another, and the next one is
    // only made once the code behind the last answer has run. Looking again on
    // the next turn of the event loop is what tells the two apart.
    const check = () => setTimeout(() => {
      if (pending === 0) done();
    }, 0);
    const timer = setTimeout(done, limitMS);
    settledListeners.add(check);
  });
}

/**
 * whenSafeToReload waits for deliveries like `whenDeliveriesSettle` and answers
 * whether the page may still reload itself without being asked. It may not once
 * the reader has touched it - seconds have passed since they came back, and they
 * may be in the middle of a reply - nor while the app is in the background with
 * requests that wait for them to return.
 */
export async function whenSafeToReload(limitMS: number): Promise<boolean> {
  let touched = false;
  const note = () => {
    touched = true;
  };
  const signs = ["pointerdown", "keydown"] as const;
  signs.forEach((sign) => window.addEventListener(sign, note, { capture: true, passive: true }));
  try {
    await whenDeliveriesSettle(limitMS);
  } finally {
    signs.forEach((sign) => window.removeEventListener(sign, note, { capture: true }));
  }
  return !touched && (pending === 0 || !pageHidden());
}

type MoveJob<T> = { ids: number[]; resolve: (value: T | PromiseLike<T>) => void; reject: (err: unknown) => void };

/**
 * createMoveBatcher joins the moves handed over in one go into as few requests
 * as possible. Leaving the app commits every open undo window at once, which was
 * one request per swiped message: each waited its turn behind the others on the
 * server and each was one more connection for the phone to cut.
 *
 * The joined request leaves in a microtask, so it is on its way before the event
 * handler that hid the page returns to the browser. `limit` is how many messages
 * share a request; a caller with more travels alone. When a refusal may be about
 * one of the messages (`concernsMessages`), the callers are asked about
 * separately - otherwise one message that cannot be moved would report every
 * message it happened to travel with as failed. Any other refusal would only be
 * repeated once per caller. They all hear back together, so failures that share a
 * reason can share a notice.
 */
export function createMoveBatcher<T>(
  send: (csrf: string, ids: number[], mailboxID: number) => Promise<T>,
  limit: number,
  concernsMessages: (err: unknown) => boolean
): (csrf: string, ids: number[], mailboxID: number) => Promise<T> {
  let queue: { csrf: string; mailboxID: number; size: number; jobs: MoveJob<T>[] }[] = [];

  function flush() {
    const batches = queue;
    queue = [];
    for (const { csrf, mailboxID, jobs } of batches) {
      const ids = Array.from(new Set(jobs.flatMap((job) => job.ids)));
      send(csrf, ids, mailboxID).then(
        (value) => jobs.forEach((job) => job.resolve(value)),
        async (err) => {
          if (jobs.length === 1 || !concernsMessages(err)) {
            jobs.forEach((job) => job.reject(err));
            return;
          }
          const answers = await Promise.allSettled(jobs.map((job) => send(csrf, job.ids, mailboxID)));
          answers.forEach((answer, index) => {
            if (answer.status === "fulfilled") jobs[index].resolve(answer.value);
            else jobs[index].reject(answer.reason);
          });
        }
      );
    }
  }

  return (csrf, ids, mailboxID) => new Promise<T>((resolve, reject) => {
    if (queue.length === 0) queueMicrotask(flush);
    let batch = queue.find((entry) =>
      entry.csrf === csrf && entry.mailboxID === mailboxID && entry.size + ids.length <= limit);
    if (!batch) {
      batch = { csrf, mailboxID, size: 0, jobs: [] };
      queue.push(batch);
    }
    batch.size += ids.length;
    batch.jobs.push({ ids, resolve, reject });
  });
}
