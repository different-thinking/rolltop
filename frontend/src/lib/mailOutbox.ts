// File overview: Mail the reader sent while the server could not be reached. It
// waits here, per user, until a connection carries it to the server.
//
// Eight properties keep the outbox honest.
//
//   - Every message carries the name its first attempt was sent under
//     (`requestID`), and keeps it. The server mails a name once, so a send whose
//     answer was lost on the way back is asked about again, never sent again.
//   - What waits is the payload the composer had finished, encryption included.
//     The composer refuses to hand over text that may only leave the device
//     encrypted (`ComposeBox.submit`); nothing here can tell it apart.
//   - The offline store is the queue; the list in memory only draws it. Several
//     tabs share it, so the flush reads a message again right before sending it:
//     one another tab sent, discarded or opened for editing is gone or held.
//   - Nothing is evicted. The set is bounded in messages and bytes, and past
//     that the composer keeps the message and says so. A browser that cannot
//     keep anything past the tab does not queue either: a message the reader
//     believes sent must not vanish with a closed tab.
//   - The flush goes oldest first and stops at the first request nobody
//     answered, so a flickering connection is not asked about the rest.
//   - A message the server refused stays with the refusal on it and waits for the
//     reader. One it could not pass on yet ("deferred": the outgoing server is
//     down) keeps its place in line, with the reason on it. One of which nobody knows whether it arrived ("unconfirmed") waits
//     too: only the reader can decide to risk sending it twice.
//   - A message opened for editing is held: it is not sent behind the reader's
//     back, and it stays here until its edited version is on its way.
//   - Signing out keeps the queue, another user signing in on this browser drops
//     it (`clearOtherOfflineUsers`), like the calendar's.

import { useEffect, useSyncExternalStore } from "react";
import type { ComposeAttachmentUpload, ComposeForm } from "../types";
import { clearComposeRecovery } from "./composeLocal";
import { deleteOfflineEntries, listOfflineEntries, loadOfflineEntry, offlineStoreIsDurable, saveOfflineEntry } from "./offlineStore";
import { newRequestID } from "./requestID";

export type QueuedMailState = "waiting" | "refused" | "unconfirmed" | "held";

/** QueuedMailSummary is what the outbox shows of a message. */
export type QueuedMailSummary = {
  requestID: string;
  createdAt: number;
  state: QueuedMailState;
  /** error is what the server said about the last attempt, if it answered. */
  error: string;
  subject: string;
  recipients: string;
  attachmentCount: number;
  /** editable is false for a signed or encrypted message: its text is sealed. */
  editable: boolean;
};

export type QueuedMail = QueuedMailSummary & { form: ComposeForm; attachments: ComposeAttachmentUpload[] };

const kind = "mail-outbox";
let activeUserID = 0;
let items: QueuedMailSummary[] = [];
let refreshes = 0;
let loaded: Promise<void> | null = null;
const listeners = new Set<() => void>();

function notify() {
  listeners.forEach((listener) => listener());
}

function validItem(value: unknown): value is QueuedMail {
  if (!value || typeof value !== "object") return false;
  const item = value as Record<string, unknown>;
  return typeof item.requestID === "string" && item.requestID !== "" && typeof item.createdAt === "number" &&
    typeof item.state === "string" && Boolean(item.form) && typeof item.form === "object" && Array.isArray(item.attachments);
}

function summaryOf({ form: _form, attachments: _attachments, ...summary }: QueuedMail): QueuedMailSummary {
  return summary;
}

// How an attempt ended where the browser could not write it down. It counts in
// this tab all the same, or the message would be offered again every minute.
const unsaved = new Map<string, Pick<QueuedMail, "state" | "error">>();

/** loadQueuedMail reads one message as the store holds it now. */
export async function loadQueuedMail(userID: number, requestID: string): Promise<QueuedMail | null> {
  const stored = await loadOfflineEntry<unknown>(userID, kind, requestID);
  return validItem(stored?.data) ? { ...stored.data, ...unsaved.get(requestID) } : null;
}

async function storedQueue(userID: number): Promise<QueuedMailSummary[]> {
  const entries = await listOfflineEntries(userID, kind);
  const mails = await Promise.all(entries.map((entry) => loadQueuedMail(userID, entry.name)));
  return mails.filter((mail) => mail !== null).map(summaryOf)
    .sort((left, right) => left.createdAt - right.createdAt || left.requestID.localeCompare(right.requestID));
}

/** refreshMailOutbox redraws one user's queue from the store. */
async function refreshMailOutbox(userID: number): Promise<void> {
  if (activeUserID !== userID) return;
  const turn = ++refreshes;
  const next = await storedQueue(userID);
  if (activeUserID !== userID || turn !== refreshes) return;
  items = next;
  notify();
}

/** loadMailOutbox makes one user's queue the one in memory. */
export async function loadMailOutbox(userID: number): Promise<QueuedMailSummary[]> {
  if (activeUserID !== userID) {
    activeUserID = userID;
    items = [];
    notify();
    loaded = userID > 0 ? refreshMailOutbox(userID) : null;
    listenToOtherTabs();
  }
  await loaded;
  return activeUserID === userID ? items : [];
}

// Tabs tell each other that the stored queue changed; what changed is read from
// the store, so a message lost on the way costs a stale list and nothing else.
let channel: BroadcastChannel | null = null;

function listenToOtherTabs() {
  if (channel || typeof BroadcastChannel === "undefined") return;
  channel = new BroadcastChannel("rolltop-mail-outbox");
  channel.onmessage = () => void refreshMailOutbox(activeUserID);
}

async function changed(userID: number): Promise<void> {
  channel?.postMessage("changed");
  await refreshMailOutbox(userID);
}

export function mailOutboxSnapshot(): QueuedMailSummary[] {
  return items;
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

const nothingQueued: QueuedMailSummary[] = [];

/** useMailOutbox is the signed-in user's outbox as React state. */
export function useMailOutbox(userID: number): QueuedMailSummary[] {
  useEffect(() => {
    void loadMailOutbox(userID);
  }, [userID]);
  const snapshot = useSyncExternalStore(subscribe, mailOutboxSnapshot, () => nothingQueued);
  return activeUserID === userID ? snapshot : nothingQueued;
}

// --- One at a time ----------------------------------------------------------

const held = new Set<string>();

/** exclusively runs work under a name no tab holds, and answers null when one
 * does. A browser without Web Locks (plain http) keeps only this tab's own
 * work apart; two tabs sending one message are then sorted out by its name. */
async function exclusively<T>(name: string, work: () => Promise<T>): Promise<T | null> {
  const lock = `rolltop-mail-outbox:${name}`;
  if (held.has(lock)) return null;
  held.add(lock);
  try {
    if (typeof navigator === "undefined" || !navigator.locks) return await work();
    return await navigator.locks.request(lock, { ifAvailable: true }, async (granted) => (granted ? work() : null));
  } finally {
    held.delete(lock);
  }
}

// --- Changes ----------------------------------------------------------------

function payloadBytes(mail: QueuedMail): number {
  return JSON.stringify(mail.form).length + mail.attachments.reduce((total, attachment) => total + attachment.file.size, 0);
}

function store(userID: number, mail: QueuedMail, replaces = ""): Promise<boolean> {
  return saveOfflineEntry(userID, kind, mail.requestID, mail, { bytes: payloadBytes(mail), replaces });
}

/** drop deletes one message, and the composer's recovery copy of its edited
 * version with it: what left the outbox leaves no text behind. */
async function drop(userID: number, requestID: string): Promise<void> {
  unsaved.delete(requestID);
  await deleteOfflineEntries(userID, kind, [requestID]);
  clearComposeRecovery(userID, `outbox:${requestID}`);
}

/** update restates one stored message, unless it is gone or being sent. */
async function update(userID: number, requestID: string, change: (mail: QueuedMail) => QueuedMail): Promise<QueuedMail | null> {
  const next = await exclusively(`mail:${requestID}`, async () => {
    const mail = await loadQueuedMail(userID, requestID);
    if (!mail) return null;
    const changedMail = change(mail);
    if (!(await store(userID, changedMail, requestID))) return null;
    unsaved.delete(requestID);
    if (changedMail.requestID !== requestID) await drop(userID, requestID);
    return changedMail;
  });
  await changed(userID);
  return next;
}

/**
 * enqueueMail keeps a finished message until it can be sent. `replaces` names the
 * waiting message this one is the edited version of. It answers false when the
 * browser has no room for it or could not keep it past this tab.
 */
export async function enqueueMail(
  userID: number,
  mail: { requestID: string; form: ComposeForm; attachments: ComposeAttachmentUpload[]; replaces?: string }
): Promise<boolean> {
  const { form, requestID } = mail;
  const existing = form.include_attachment_ids?.length || 0;
  const kept = await store(userID, {
    requestID,
    createdAt: Date.now(),
    state: "waiting",
    error: "",
    subject: form.subject.trim(),
    recipients: [form.to, form.cc, form.bcc].map((field) => field.trim()).filter(Boolean).join(", "),
    attachmentCount: mail.attachments.filter((attachment) => !attachment.inline).length + existing + (form.forward_attachment_message_id ? 1 : 0),
    editable: !form.pgp_encrypted && !form.pgp_signed,
    form,
    attachments: mail.attachments
  }, mail.replaces);
  if (kept && !offlineStoreIsDurable()) {
    await deleteOfflineEntries(userID, kind, [requestID]);
    return false;
  }
  if (!kept) return false;
  if (mail.replaces && mail.replaces !== requestID) await drop(userID, mail.replaces);
  // A browser short of space may drop what a site stored unless it was asked not to.
  void navigator.storage?.persist?.().catch(() => false);
  await changed(userID);
  return true;
}

/** removeQueuedMail takes a message out. It answers false while the message is
 * being sent: it may be out already. */
export async function removeQueuedMail(userID: number, requestID: string): Promise<boolean> {
  const removed = await exclusively(`mail:${requestID}`, async () => {
    await drop(userID, requestID);
    return true;
  });
  await changed(userID);
  return removed === true;
}

// Composers of this tab that have a message open, by its name.
const editing = new Map<string, number>();
const editLock = (requestID: string) => `rolltop-mail-outbox:edit:${requestID}`;

/** keepForEditing says that a composer has a message open, to every tab, until
 * the function it returns is called. */
export function keepForEditing(requestID: string): () => void {
  editing.set(requestID, (editing.get(requestID) || 0) + 1);
  let release = () => {};
  const closed = new Promise<void>((resolve) => {
    release = resolve;
  });
  if (typeof navigator !== "undefined" && navigator.locks) {
    void navigator.locks.request(editLock(requestID), { mode: "shared" }, () => closed);
  }
  return () => {
    const left = (editing.get(requestID) || 1) - 1;
    if (left > 0) editing.set(requestID, left);
    else editing.delete(requestID);
    release();
  };
}

async function openInAComposer(requestID: string): Promise<boolean> {
  if (editing.has(requestID)) return true;
  if (typeof navigator === "undefined" || !navigator.locks) return false;
  return navigator.locks.request(editLock(requestID), { ifAvailable: true }, async (granted) => granted === null);
}

/** retryQueuedMail puts a message back in line. One that may have arrived gets a
 * new name, because the server never mails the old one again. One that is open
 * in a composer stays: the reader would send it as it was and as edited. */
export async function retryQueuedMail(userID: number, requestID: string): Promise<boolean> {
  if (await openInAComposer(requestID)) return false;
  return (await update(userID, requestID, (mail) => ({
    ...mail,
    requestID: mail.state === "unconfirmed" ? newRequestID() : mail.requestID,
    state: "waiting",
    error: ""
  }))) !== null;
}

const opening = new Map<string, Promise<QueuedMail | null>>();

/** openQueuedMail hands a message to the composer and stops the flush from
 * sending it meanwhile. The edited version is a message with a name of its own,
 * so if the lost answer to the first attempt was "sent", both arrive: editing
 * offline cannot find that out. A composer that asks twice at once, as every
 * effect does in a development build, gets one answer. */
export function openQueuedMail(userID: number, requestID: string): Promise<QueuedMail | null> {
  const key = `${userID}:${requestID}`;
  let open = opening.get(key);
  if (!open) {
    open = update(userID, requestID, (mail) => (mail.state === "waiting" ? { ...mail, state: "held" } : mail))
      .finally(() => opening.delete(key));
    opening.set(key, open);
  }
  return open;
}

// --- Sending ----------------------------------------------------------------

/** MailFailure sorts a failed attempt: nobody answered, not yet, nobody knows, or
 * no. */
export type MailFailure = "undelivered" | "deferred" | "unconfirmed" | "refused";
export type MailFlushOutcome = { sent: number; warnings: string[]; refused: number; unconfirmed: number };

let flushing: { userID: number; promise: Promise<MailFlushOutcome> } | null = null;

/** flushMailOutbox sends what is waiting, oldest first. One flush runs at a time;
 * a second call joins it, and one in another tab leaves this one nothing to do. */
export function flushMailOutbox(
  userID: number,
  send: (mail: QueuedMail) => Promise<{ warning?: string }>,
  classify: (err: unknown) => MailFailure,
  describe: (err: unknown) => string
): Promise<MailFlushOutcome> {
  if (flushing && flushing.userID === userID) return flushing.promise;
  const promise: Promise<MailFlushOutcome> = (async () => {
    const outcome: MailFlushOutcome = { sent: 0, warnings: [], refused: 0, unconfirmed: 0 };
    await exclusively(`user:${userID}`, async () => {
      // The queue is read anew each time, for the mail queued meanwhile. What is
      // still waiting after its turn has had it.
      const tried = new Set<string>();
      for (;;) {
        const next = (await storedQueue(userID)).find((mail) => mail.state === "waiting" && !tried.has(mail.requestID));
        // A sign-out in the middle: the next request would carry a session that
        // is no longer this reader's.
        if (!next || activeUserID !== userID) return;
        const { requestID } = next;
        tried.add(requestID);
        const goOn = await exclusively(`mail:${requestID}`, () => sendOne(userID, requestID, outcome, send, classify, describe));
        await changed(userID);
        if (goOn === false) return;
      }
    });
    return outcome;
  })().finally(() => {
    if (flushing?.promise === promise) flushing = null;
  });
  flushing = { userID, promise };
  return promise;
}

async function sendOne(
  userID: number,
  requestID: string,
  outcome: MailFlushOutcome,
  send: (mail: QueuedMail) => Promise<{ warning?: string }>,
  classify: (err: unknown) => MailFailure,
  describe: (err: unknown) => string
): Promise<boolean> {
  const mail = await loadQueuedMail(userID, requestID);
  if (!mail || mail.state !== "waiting") return true;
  let result: { warning?: string };
  try {
    result = await send(mail);
  } catch (err) {
    const failure = classify(err);
    if (failure === "undelivered") return false;
    if (failure !== "deferred") outcome[failure] += 1;
    const ended: Pick<QueuedMail, "state" | "error"> = { state: failure === "deferred" ? "waiting" : failure, error: describe(err) };
    if (await store(userID, { ...mail, ...ended }, requestID)) unsaved.delete(requestID);
    else unsaved.set(requestID, ended);
    return true;
  }
  await drop(userID, requestID);
  outcome.sent += 1;
  if (result.warning) outcome.warnings.push(result.warning);
  return true;
}

/** resetMailOutboxForTests forgets the queue in memory. Tests only. */
export function resetMailOutboxForTests(): void {
  activeUserID = 0;
  items = [];
  loaded = null;
  flushing = null;
  held.clear();
  opening.clear();
  editing.clear();
  unsaved.clear();
}
