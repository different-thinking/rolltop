import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, api } from "../api";
import type { AddToast } from "../appTypes";
import { deliverRequest, whenDeliveriesSettle, whenSafeToReload } from "./deliver";
import { reportFailure, reportFilingFailure } from "./filingFailures";

let visibility: DocumentVisibilityState = "visible";

function setVisibility(state: DocumentVisibilityState) {
  visibility = state;
  document.dispatchEvent(new Event("visibilitychange"));
}

function lostConnection() {
  return new TypeError("Failed to fetch");
}

function answer(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), { status, headers: { "Content-Type": "application/json" } });
}

function sentBody(call: unknown[]): Record<string, unknown> {
  return JSON.parse(String((call[1] as RequestInit).body));
}

function sentIDs(call: unknown[]): number[] {
  return sentBody(call).message_ids as number[];
}

function requestID(call: unknown[]): string {
  return ((call[1] as RequestInit).headers as Record<string, string>)["X-Rolltop-Request"];
}

beforeEach(() => {
  vi.useFakeTimers();
  visibility = "visible";
  vi.spyOn(document, "visibilityState", "get").mockImplementation(() => visibility);
});

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("deliverRequest", () => {
  it("waits for the reader to return before sending an interrupted request again", async () => {
    const send = vi.fn().mockRejectedValueOnce(lostConnection()).mockResolvedValue("moved");
    setVisibility("hidden");
    const done = deliverRequest(send);
    await vi.advanceTimersByTimeAsync(60 * 60 * 1000);
    expect(send).toHaveBeenCalledTimes(1);
    setVisibility("visible");
    await vi.advanceTimersByTimeAsync(500);
    await expect(done).resolves.toBe("moved");
    expect(send.mock.calls).toEqual([[true], [false]]);
  });

  it("does not count attempts the reader left the app during", async () => {
    let fail: (err: unknown) => void = () => undefined;
    const send = vi.fn(() => new Promise<string>((_, reject) => { fail = reject; }));
    const done = deliverRequest(send);
    for (let round = 0; round < 10; round += 1) {
      setVisibility("hidden");
      setVisibility("visible");
      fail(lostConnection());
      await vi.advanceTimersByTimeAsync(500);
    }
    expect(send).toHaveBeenCalledTimes(11);
    send.mockResolvedValue("moved");
    fail(lostConnection());
    await vi.advanceTimersByTimeAsync(500);
    await expect(done).resolves.toBe("moved");
  });

  it("gives up on screen after a few attempts", async () => {
    const send = vi.fn().mockRejectedValue(lostConnection());
    const done = expect(deliverRequest(send)).rejects.toThrow("Failed to fetch");
    await vi.advanceTimersByTimeAsync(10_000);
    await done;
    expect(send).toHaveBeenCalledTimes(4);
  });

  it("takes the server's refusal as final", async () => {
    const send = vi.fn().mockRejectedValue(new Error("could not move message"));
    await expect(deliverRequest(send)).rejects.toThrow("could not move message");
    expect(send).toHaveBeenCalledTimes(1);
  });

  it("says at once that there is no connection, unless the reader has just come back", async () => {
    vi.spyOn(navigator, "onLine", "get").mockReturnValue(false);
    const send = vi.fn().mockRejectedValue(lostConnection());
    await expect(deliverRequest(send)).rejects.toThrow("Failed to fetch");
    expect(send).toHaveBeenCalledTimes(1);

    send.mockClear();
    setVisibility("hidden");
    const done = expect(deliverRequest(send)).rejects.toThrow("Failed to fetch");
    await vi.advanceTimersByTimeAsync(0);
    setVisibility("visible");
    await vi.advanceTimersByTimeAsync(10_000);
    await done;
    expect(send.mock.calls.length).toBeGreaterThan(1);
  });

  it("holds a reload until interrupted requests are through, but not forever", async () => {
    const send = vi.fn().mockRejectedValueOnce(lostConnection()).mockResolvedValue("moved");
    const done = deliverRequest(send);
    let settled = false;
    const wait = whenDeliveriesSettle(15_000).then(() => { settled = true; });
    await vi.advanceTimersByTimeAsync(100);
    expect(settled).toBe(false);
    await vi.advanceTimersByTimeAsync(401);
    await Promise.all([done, wait]);
    expect(settled).toBe(true);
  });

  it("holds a reload through requests made one after another", async () => {
    const sent: number[] = [];
    const conversation = (async () => {
      for (const id of [1, 2, 3]) {
        await deliverRequest(async () => {
          await new Promise((resolve) => setTimeout(resolve, 50));
          sent.push(id);
        });
      }
    })();
    const wait = whenDeliveriesSettle(15_000).then(() => expect(sent).toEqual([1, 2, 3]));
    await vi.advanceTimersByTimeAsync(1000);
    await Promise.all([conversation, wait]);
  });

  it("does not reload under a reader who has started something", async () => {
    const slow = () => deliverRequest(() => new Promise<void>((resolve) => setTimeout(resolve, 50)));
    const untouched = whenSafeToReload(15_000);
    await vi.advanceTimersByTimeAsync(0);
    await expect(untouched).resolves.toBe(true);

    void slow();
    const touched = whenSafeToReload(15_000);
    window.dispatchEvent(new Event("keydown"));
    await vi.advanceTimersByTimeAsync(100);
    await expect(touched).resolves.toBe(false);

    void slow();
    const again = whenSafeToReload(15_000);
    await vi.advanceTimersByTimeAsync(100);
    await expect(again).resolves.toBe(true);
  });
});

describe("moves committed by leaving the app", () => {
  it("leave joined per folder and survive the connection being cut", async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(lostConnection())
      .mockRejectedValueOnce(lostConnection())
      .mockRejectedValueOnce(lostConnection())
      .mockImplementation(async () => answer({ ok: true, queued: false, moved: 0, mailbox: "Trash" }));
    vi.stubGlobal("fetch", fetchMock);
    setVisibility("hidden");
    const moves = Promise.all([1, 2, 3, 4, 5, 6, 7].map((id) =>
      api.bulkMoveMessages("csrf", [id], id === 7 ? 90 : 80, { keepalive: true })));
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock.mock.calls.map(sentIDs)).toEqual([[1, 2, 3, 4, 5], [6], [7]]);
    expect(fetchMock.mock.calls.every((call) => call[1].keepalive === true)).toBe(true);

    setVisibility("visible");
    await vi.advanceTimersByTimeAsync(500);
    expect((await moves).every((result) => result.ok)).toBe(true);
    expect(fetchMock.mock.calls.slice(3).map(sentIDs)).toEqual([[1, 2, 3, 4, 5], [6], [7]]);
  });

  it("does not let one refused message fail the others it travelled with", async () => {
    vi.stubGlobal("fetch", vi.fn(async (_url: string, init: RequestInit) =>
      sentIDs([null, init]).includes(2)
        ? answer({ error: "could not move messages" }, 502)
        : answer({ ok: true, queued: false, moved: 1, mailbox: "Trash" })));
    const results = Promise.allSettled([1, 2, 3].map((id) =>
      api.bulkMoveMessages("csrf", [id], 80, { keepalive: true })));
    await vi.advanceTimersByTimeAsync(0);
    const settled = await results;
    expect(settled.map((result) => result.status)).toEqual(["fulfilled", "rejected", "fulfilled"]);
    expect((settled[1] as PromiseRejectedResult).reason).toBeInstanceOf(ApiError);
  });

  it("asks once when the refusal is not about a message", async () => {
    for (const refusal of [
      () => answer({ error: "could not schedule bulk move" }, 503),
      () => answer({ error: "login required" }, 401),
      () => new Response("<html><title>Bad Gateway</title></html>", { status: 502 })
    ]) {
      const fetchMock = vi.fn(async () => refusal());
      vi.stubGlobal("fetch", fetchMock);
      const settled = await Promise.allSettled([1, 2, 3].map((id) =>
        api.bulkMoveMessages("csrf", [id], 80, { keepalive: true })));
      expect(settled.every((result) => result.status === "rejected")).toBe(true);
      expect(fetchMock).toHaveBeenCalledTimes(1);
    }
  });
});

describe("a request sent again", () => {
  it("names the decision it repeats", async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(lostConnection())
      .mockImplementation(async () => answer({ ok: true, updated: 1 }));
    vi.stubGlobal("fetch", fetchMock);
    const first = api.bulkRead("csrf", [1], true);
    await vi.advanceTimersByTimeAsync(500);
    await first;
    await api.bulkRead("csrf", [1], true);
    const [sent, repeated, another] = fetchMock.mock.calls.map(requestID);
    expect(sent).toMatch(/^[0-9a-f]{32}$/);
    expect(repeated).toBe(sent);
    expect(another).not.toBe(sent);
  });

  it("does not ask for a snooze that has run out", async () => {
    const fetchMock = vi.fn().mockRejectedValue(lostConnection());
    vi.stubGlobal("fetch", fetchMock);
    setVisibility("hidden");
    const snooze = api.snoozeMessage("csrf", 1, new Date(Date.now() + 60 * 60 * 1000), { keepalive: true });
    await vi.advanceTimersByTimeAsync(2 * 60 * 60 * 1000);
    setVisibility("visible");
    await vi.advanceTimersByTimeAsync(500);
    await expect(snooze).resolves.toMatchObject({ ok: true });
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("does not take mail that arrived after a whole filter was deleted", async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(lostConnection())
      .mockImplementation(async () => answer({ ok: true, queued: false, matched: 0, skipped: 0, runs: [] }));
    vi.stubGlobal("fetch", fetchMock);
    const decidedAt = new Date().toISOString();
    const done = api.scopeTrashMessages("csrf", { mailboxID: 7, query: "" });
    await vi.advanceTimersByTimeAsync(500);
    await done;
    expect(fetchMock.mock.calls.map((call) => sentBody(call).before)).toEqual(["", decidedAt]);
  });
});

describe("reportFilingFailure", () => {
  it("says a shared reason once and brings every message back", async () => {
    const addToast = vi.fn<AddToast>(() => 1);
    const shown: number[] = [];
    for (const id of [1, 2, 3]) {
      reportFilingFailure(addToast, "Move to trash failed: The server could not be reached..", [id], () => shown.push(id));
    }
    await vi.advanceTimersByTimeAsync(400);
    expect(addToast).toHaveBeenCalledTimes(1);
    expect(addToast.mock.calls[0][0]).toBe("Move to trash failed: The server could not be reached. 3 messages stay hidden here until you show them again.");
    addToast.mock.calls[0][2]?.onUndo();
    expect(shown).toEqual([1, 2, 3]);
  });

  it("reloads the list once however many messages come back", async () => {
    const addToast = vi.fn<AddToast>(() => 1);
    const reload = vi.fn();
    for (const id of [1, 2, 3]) reportFilingFailure(addToast, "Delete failed: no.", [id], () => undefined, reload);
    await vi.advanceTimersByTimeAsync(400);
    addToast.mock.calls[0][2]?.onUndo();
    expect(reload).toHaveBeenCalledTimes(1);
  });

  it("waits for the reader, and says a failure that hides nothing once too", async () => {
    const addToast = vi.fn<AddToast>(() => 1);
    setVisibility("hidden");
    for (let i = 0; i < 4; i += 1) reportFailure(addToast, "Mark read failed: You are offline.");
    await vi.advanceTimersByTimeAsync(60_000);
    expect(addToast).not.toHaveBeenCalled();
    setVisibility("visible");
    await vi.advanceTimersByTimeAsync(0);
    expect(addToast.mock.calls).toEqual([["Mark read failed: You are offline.", "error"]]);
  });
});
