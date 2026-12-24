import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../api";
import { mailFailure, sendUnanswered } from "../features/compose/sendFailure";
import type { ComposeAttachmentUpload, ComposeForm } from "../types";
import { blankComposeForm } from "./composeLoad";
import { loadComposeRecovery, saveComposeRecovery } from "./composeLocal";
import {
  enqueueMail,
  flushMailOutbox,
  keepForEditing,
  loadMailOutbox,
  loadQueuedMail,
  mailOutboxSnapshot,
  openQueuedMail,
  removeQueuedMail,
  resetMailOutboxForTests,
  retryQueuedMail,
  type QueuedMail
} from "./mailOutbox";
import { clearOfflineUser, clearOtherOfflineUsers, saveOfflineEntry, useMemoryOfflineStoreForTests } from "./offlineStore";

vi.mock("./offlineStore", async (load) => {
  const real = await load<typeof import("./offlineStore")>();
  return { ...real, saveOfflineEntry: vi.fn(real.saveOfflineEntry) };
});

const form = (subject: string, extra: Partial<ComposeForm> = {}): ComposeForm => ({
  ...blankComposeForm(new URLSearchParams()), to: "you@example.test", subject, body: subject, ...extra
});
const file = (bytes: number): ComposeAttachmentUpload => {
  const data = new File([new Uint8Array(bytes)], "a.bin");
  return { field: "a", filename: "a.bin", content_type: "application/octet-stream", content_id: "a@x", inline: false, size: bytes, file: data };
};
const queue = (name: string, extra: Partial<ComposeForm> = {}, attachments: ComposeAttachmentUpload[] = [], userID = 1) =>
  enqueueMail(userID, { requestID: name, form: form(name, extra), attachments });
const flush = (send: (mail: QueuedMail) => Promise<{ warning?: string }>, userID = 1) =>
  flushMailOutbox(userID, send, mailFailure, (err) => (err as Error).message);
const states = () => Object.fromEntries(mailOutboxSnapshot().map((mail) => [mail.requestID, mail.state]));

describe("mail outbox", () => {
  let restore: () => void;
  beforeEach(async () => {
    restore = useMemoryOfflineStoreForTests();
    resetMailOutboxForTests();
    vi.useFakeTimers({ toFake: ["Date"], now: 1_000 });
    await loadMailOutbox(1);
  });
  afterEach(() => {
    vi.useRealTimers();
    resetMailOutboxForTests();
    restore();
  });
  const queueInOrder = async (...names: string[]) => {
    for (const name of names) {
      vi.advanceTimersByTime(1_000);
      expect(await queue(name)).toBe(true);
    }
  };

  it("sends oldest first, under the name each message had, and empties itself", async () => {
    await queueInOrder("m-b", "m-a");
    const sent: string[] = [];
    const outcome = await flush(async (mail) => {
      sent.push(`${mail.requestID}:${mail.form.subject}`);
      return mail.requestID === "m-a" ? { warning: "not filed" } : {};
    });
    expect(sent).toEqual(["m-b:m-b", "m-a:m-a"]);
    expect(outcome).toEqual({ sent: 2, warnings: ["not filed"], refused: 0, unconfirmed: 0 });
    expect(mailOutboxSnapshot()).toEqual([]);
  });

  it("stops at an unanswered request and asks again under the same name", async () => {
    await queueInOrder("m-1", "m-2");
    const asked: string[] = [];
    await flush(async (mail) => {
      asked.push(mail.requestID);
      throw new TypeError("Failed to fetch");
    });
    expect(asked).toEqual(["m-1"]);
    expect(states()).toEqual({ "m-1": "waiting", "m-2": "waiting" });
    await flush(async (mail) => {
      asked.push(mail.requestID);
      return {};
    });
    expect(asked).toEqual(["m-1", "m-1", "m-2"]);
  });

  it("keeps a refused and an unconfirmed message for the reader and goes on with the rest", async () => {
    await queueInOrder("m-refused", "m-unknown", "m-fine");
    const answers: Record<string, unknown> = {
      "m-refused": new ApiError(400, "550 no such user"),
      "m-unknown": new ApiError(409, "may have arrived", { code: "send_unconfirmed" })
    };
    const send = vi.fn(async (mail: QueuedMail) => {
      if (answers[mail.requestID]) throw answers[mail.requestID];
      return {};
    });
    expect(await flush(send)).toEqual({ sent: 1, warnings: [], refused: 1, unconfirmed: 1 });
    expect(states()).toEqual({ "m-refused": "refused", "m-unknown": "unconfirmed" });
    expect(mailOutboxSnapshot()[0].error).toBe("550 no such user");
    await flush(send);
    expect(send).toHaveBeenCalledTimes(3);

    await retryQueuedMail(1, "m-refused");
    await retryQueuedMail(1, "m-unknown");
    const names = mailOutboxSnapshot().map((mail) => mail.requestID);
    expect(names).toContain("m-refused");
    expect(names).not.toContain("m-unknown");
    expect(names).toHaveLength(2);
    expect(new Set(Object.values(states()))).toEqual(new Set(["waiting"]));
  });

  it("does not offer a refused message again when the browser cannot store the refusal", async () => {
    await queueInOrder("m-1");
    const send = vi.fn(async () => {
      vi.mocked(saveOfflineEntry).mockResolvedValueOnce(false);
      throw new ApiError(400, "no such recipient");
    });
    await flush(send);
    await flush(send);
    expect(send).toHaveBeenCalledTimes(1);
    expect(mailOutboxSnapshot()).toMatchObject([{ state: "refused", error: "no such recipient" }]);
    expect(await retryQueuedMail(1, "m-1")).toBe(true);
    expect(states()).toEqual({ "m-1": "waiting" });
  });

  it("keeps a message the outgoing server could not take yet in line, with the reason, and goes on", async () => {
    await queueInOrder("m-late", "m-fine");
    let down = true;
    const send = async (mail: QueuedMail) => {
      if (down && mail.requestID === "m-late") throw new ApiError(400, "connect to SMTP server: refused", { code: "send_deferred" });
      return {};
    };
    expect(await flush(send)).toEqual({ sent: 1, warnings: [], refused: 0, unconfirmed: 0 });
    expect(mailOutboxSnapshot().map(({ requestID, state, error }) => [requestID, state, error]))
      .toEqual([["m-late", "waiting", "connect to SMTP server: refused"]]);
    down = false;
    expect(await flush(send)).toMatchObject({ sent: 1 });
    expect(mailOutboxSnapshot()).toEqual([]);
  });

  it("sends mail queued while it is sending", async () => {
    await queueInOrder("m-1");
    const sent: string[] = [];
    await flush(async (mail) => {
      sent.push(mail.requestID);
      if (mail.requestID === "m-1") await queueInOrder("m-2");
      return {};
    });
    expect(sent).toEqual(["m-1", "m-2"]);
  });

  it("gives one answer to a composer that asks for its message twice at once", async () => {
    await queueInOrder("m-1");
    const [first, second] = await Promise.all([openQueuedMail(1, "m-1"), openQueuedMail(1, "m-1")]);
    expect(first?.form.subject).toBe("m-1");
    expect(second).toBe(first);
    expect((await openQueuedMail(1, "m-1"))?.state).toBe("held");
  });

  it("leaves no recovery copy behind of a message that left the outbox", async () => {
    localStorage.clear();
    const edited = { to: "you@example.test", cc: "", bcc: "", subject: "edited", body: "secret", bodyHTML: "secret", fromIdentityID: 1 };
    await queueInOrder("m-discarded", "m-replaced", "m-unknown", "m-sent");
    for (const mail of mailOutboxSnapshot()) saveComposeRecovery(1, `outbox:${mail.requestID}`, edited);
    saveComposeRecovery(1, "new", edited);
    expect(localStorage.length).toBe(5);

    await removeQueuedMail(1, "m-discarded");
    await enqueueMail(1, { requestID: "m-new", form: form("edited"), attachments: [], replaces: "m-replaced" });
    await flush(async (mail) => {
      if (mail.requestID === "m-unknown") throw new ApiError(409, "may have arrived", { code: "send_unconfirmed" });
      return {};
    });
    await retryQueuedMail(1, "m-unknown");
    expect(loadComposeRecovery(1, "new")?.subject).toBe("edited");
    expect(localStorage.length).toBe(1);
  });

  it("holds a message that is open in the composer until its edited version replaces it", async () => {
    await queueInOrder("m-1");
    expect((await openQueuedMail(1, "m-1"))?.form.subject).toBe("m-1");
    const send = vi.fn(async () => ({}));
    await flush(send);
    expect(send).not.toHaveBeenCalled();
    expect(states()).toEqual({ "m-1": "held" });
    expect(await enqueueMail(1, { requestID: "m-2", form: form("edited"), attachments: [], replaces: "m-1" })).toBe(true);
    expect(states()).toEqual({ "m-2": "waiting" });
  });

  it("does not put a message back in line while a composer has it open", async () => {
    await queueInOrder("m-1");
    await openQueuedMail(1, "m-1");
    const close = [keepForEditing("m-1"), keepForEditing("m-1")];
    close[0]();
    expect(await retryQueuedMail(1, "m-1")).toBe(false);
    expect(states()).toEqual({ "m-1": "held" });
    close[1]();
    expect(await retryQueuedMail(1, "m-1")).toBe(true);
    expect(states()).toEqual({ "m-1": "waiting" });
  });

  it("does not hand out or discard a message while it is being sent", async () => {
    await queueInOrder("m-1");
    const during: unknown[] = [];
    await flush(async () => {
      during.push(await openQueuedMail(1, "m-1"), await removeQueuedMail(1, "m-1"), await retryQueuedMail(1, "m-1"));
      return {};
    });
    expect(during).toEqual([null, false, false]);
    expect(mailOutboxSnapshot()).toEqual([]);
  });

  it("leaves alone what another tab discarded since the list was drawn", async () => {
    await queueInOrder("m-1", "m-2");
    const sent: string[] = [];
    await flush(async (mail) => {
      sent.push(mail.requestID);
      await removeQueuedMail(1, "m-2");
      return {};
    });
    expect(sent).toEqual(["m-1"]);
  });

  it("refuses past its bounds and drops nothing", async () => {
    const big = file(40 * 1024 * 1024);
    expect(await queue("m-big", {}, [big])).toBe(true);
    expect(await queue("m-too-much", {}, [big])).toBe(false);
    expect(await enqueueMail(1, { requestID: "m-big-2", form: form("edited"), attachments: [big], replaces: "m-big" })).toBe(true);
    for (let index = 1; index < 25; index += 1) expect(await queue(`m-${index}`)).toBe(true);
    expect(await queue("m-one-more")).toBe(false);
    expect(mailOutboxSnapshot()).toHaveLength(25);
    expect((await loadQueuedMail(1, "m-big-2"))?.attachments[0].file.size).toBe(big.size);
  });

  it("belongs to one user, survives their sign-out and not another's sign-in", async () => {
    await queueInOrder("m-1");
    await saveOfflineEntry(1, "compose-sender", "sender", { from: "me", identities: [] });
    await clearOfflineUser(1);
    resetMailOutboxForTests();
    expect(await loadMailOutbox(2)).toEqual([]);
    expect(await loadQueuedMail(2, "m-1")).toBeNull();
    expect(await loadMailOutbox(1)).toHaveLength(1);
    await clearOtherOfflineUsers(2);
    expect(await loadQueuedMail(1, "m-1")).toBeNull();
  });

  it("stops when the reader signs out in the middle", async () => {
    await queueInOrder("m-1", "m-2");
    const sent: string[] = [];
    await flush(async (mail) => {
      sent.push(mail.requestID);
      await loadMailOutbox(0);
      return {};
    });
    expect(sent).toEqual(["m-1"]);
    expect(await loadQueuedMail(1, "m-2")).not.toBeNull();
  });

  it("offers no editing for a sealed message", async () => {
    await queue("m-plain");
    await queue("m-encrypted", { pgp_encrypted: true });
    await queue("m-signed", { pgp_signed: true });
    expect(mailOutboxSnapshot().filter((mail) => mail.editable).map((mail) => mail.requestID)).toEqual(["m-plain"]);
  });
});

describe("mailFailure", () => {
  it("tells an answer about the message from one about the connection", () => {
    const outcome = (status: number) => mailFailure(new ApiError(status, "x"));
    expect(mailFailure(new TypeError("Failed to fetch"))).toBe("undelivered");
    expect(mailFailure(new ApiError(400, "x", { code: "send_deferred" }))).toBe("deferred");
    expect([401, 403, 408, 429, 500, 502, 503].map(outcome)).toEqual(Array(7).fill("undelivered"));
    expect([400, 409, 413].map(outcome)).toEqual(Array(3).fill("refused"));
    expect([500, 502, 503, 504, 400].map((status) => sendUnanswered(new ApiError(status, "x")))).toEqual([false, true, true, true, false]);
  });
});
