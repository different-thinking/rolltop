import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, api } from "../api";
import type { ComposeIdentity } from "../types";
import { blankComposeForm, loadCompose } from "./composeLoad";
import { enqueueMail, resetMailOutboxForTests } from "./mailOutbox";
import { useMemoryOfflineStoreForTests } from "./offlineStore";

const identity = { id: 5, email: "me@example.test", header: "Me <me@example.test>" } as ComposeIdentity;
const offline = () => new TypeError("Failed to fetch");

describe("loadCompose", () => {
  let restore: () => void;
  beforeEach(() => {
    restore = useMemoryOfflineStoreForTests();
    resetMailOutboxForTests();
  });
  afterEach(() => {
    vi.restoreAllMocks();
    restore();
  });

  it("starts a new message offline with the identities of the last composer", async () => {
    const compose = vi.spyOn(api, "compose").mockResolvedValueOnce({
      compose: blankComposeForm(new URLSearchParams()), compose_from: "Me", from_identities: [identity]
    });
    await loadCompose(1, "");
    compose.mockRejectedValue(offline());
    const start = await loadCompose(1, "to=you%40example.test&subject=Hi");
    expect(start.identities).toEqual([identity]);
    expect(start.form).toMatchObject({ to: "you@example.test", subject: "Hi", in_reply_to_id: 0 });
    expect((await loadCompose(2, "")).identities).toEqual([]);
  });

  it("does not guess a reply, nor speak over the server", async () => {
    const compose = vi.spyOn(api, "compose").mockRejectedValue(offline());
    for (const query of ["reply=4", "reply_all=4", "forward=4", "forward_attachment=4", "draft=4"]) {
      await expect(loadCompose(1, query)).rejects.toThrow("Failed to fetch");
    }
    compose.mockRejectedValue(new ApiError(500, "broken"));
    await expect(loadCompose(1, "")).rejects.toThrow("broken");
  });

  it("opens a waiting message with its files, and says when it is gone", async () => {
    vi.spyOn(api, "compose").mockRejectedValue(offline());
    const form = { ...blankComposeForm(new URLSearchParams()), subject: "Waiting" };
    const upload = { field: "a", filename: "a.txt", content_type: "text/plain", content_id: "", inline: false, size: 1, file: new File(["x"], "a.txt") };
    await enqueueMail(1, { requestID: "m-1", form, attachments: [upload] });
    expect(await loadCompose(1, "outbox=m-1")).toMatchObject({ outboxID: "m-1", form: { subject: "Waiting" }, attachments: [{ filename: "a.txt" }] });
    await expect(loadCompose(1, "outbox=m-2")).rejects.toThrow("no longer in the outbox");
  });
});
