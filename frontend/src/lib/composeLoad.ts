// File overview: What a composer opens with. The server builds the form; while it
// cannot be reached, a new message starts from the address alone and the
// identities the last composer was opened with. A reply or a forward does not:
// its quote, its recipients and the account it is sent from are the server's to
// say, and a guess would answer from the wrong address.

import { api } from "../api";
import type { ComposeAttachmentUpload, ComposeForm, ComposeIdentity } from "../types";
import { openQueuedMail } from "./mailOutbox";
import { isNetworkError } from "./offline";
import { loadOfflineEntry, saveOfflineEntry } from "./offlineStore";

export type ComposeStart = {
  form: ComposeForm;
  from: string;
  identities: ComposeIdentity[];
  attachments: ComposeAttachmentUpload[];
  /** outboxID names the waiting message this composer edits, or "". */
  outboxID: string;
};

type Sender = Pick<ComposeStart, "from" | "identities">;

const existingMessageParams = ["draft", "reply", "reply_all", "forward", "forward_attachment"];

/** blankComposeForm is what the server answers for a message that starts from nothing. */
export function blankComposeForm(params: URLSearchParams): ComposeForm {
  const field = (name: string) => (params.get(name) || "").trim();
  return {
    to: field("to"),
    cc: field("cc"),
    bcc: field("bcc"),
    subject: field("subject"),
    body: params.get("body") || "",
    body_html: "",
    draft_message_id: 0,
    in_reply_to_id: 0,
    from_identity_id: 0
  };
}

async function savedSender(userID: number): Promise<Sender> {
  const saved = await loadOfflineEntry<Sender>(userID, "compose-sender", "sender");
  return Array.isArray(saved?.data?.identities) ? saved.data : { from: "", identities: [] };
}

async function serverForm(userID: number, query: string): Promise<Sender & { form: ComposeForm }> {
  const data = await api.compose(query);
  const sender = { from: data.compose_from, identities: data.from_identities || [] };
  void saveOfflineEntry(userID, "compose-sender", "sender", sender);
  return { ...sender, form: data.compose };
}

/** loadCompose answers with what the composer behind a compose query starts from. */
export async function loadCompose(userID: number, query: string): Promise<ComposeStart> {
  const params = new URLSearchParams(query);
  const outboxID = params.get("outbox") || "";
  if (outboxID) {
    const mail = await openQueuedMail(userID, outboxID);
    if (!mail || !mail.editable) throw new Error("This message is no longer in the outbox, or it is being sent right now.");
    const sender = await serverForm(userID, "").catch(() => savedSender(userID));
    return { from: sender.from, identities: sender.identities, form: mail.form, attachments: mail.attachments, outboxID };
  }
  try {
    return { ...(await serverForm(userID, query)), attachments: [], outboxID: "" };
  } catch (err) {
    if (!isNetworkError(err) || existingMessageParams.some((name) => params.has(name))) throw err;
    return { ...(await savedSender(userID)), form: blankComposeForm(params), attachments: [], outboxID: "" };
  }
}
