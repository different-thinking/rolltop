import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, api } from "../api";
import type { AddToast } from "../appTypes";
import { deliverRequest, whenDeliveriesSettle } from "./deliver";
import { reportFilingFailure } from "./filingFailures";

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

function sentIDs(call: unknown[]): number[] {
  return JSON.parse(String((call[1] as RequestInit).body)).message_ids;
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

  it("holds a reload until interrupted requests are through, but not forever", async () => {
    const send = vi.fn().mockRejectedValueOnce(lostConnection()).mockResolvedValue("moved");
    const done = deliverRequest(send);
    let settled = false;
    const wait = whenDeliveriesSettle(15_000).then(() => { settled = true; });
    await vi.advanceTimersByTimeAsync(100);
    expect(settled).toBe(false);
    await vi.advanceTimersByTimeAsync(400);
    await Promise.all([done, wait]);
    expect(settled).toBe(true);
  });
});

describe("moves committed by leaving the app", () => {
  it("leave as one request per folder and survive the connection being cut", async () => {
    const fetchMock = vi.fn()
      .mockRejectedValueOnce(lostConnection())
      .mockRejectedValueOnce(lostConnection())
      .mockImplementation(async () => answer({ ok: true, queued: false, moved: 0, mailbox: "Trash" }));
    vi.stubGlobal("fetch", fetchMock);
    setVisibility("hidden");
    const moves = Promise.all([1, 2, 3, 4, 5, 6, 7].map((id) =>
      api.bulkMoveMessages("csrf", [id], id === 7 ? 90 : 80, { keepalive: true })));
    await vi.advanceTimersByTimeAsync(0);
    expect(fetchMock.mock.calls.map(sentIDs)).toEqual([[1, 2, 3, 4, 5, 6], [7]]);
    expect(fetchMock.mock.calls.every((call) => call[1].keepalive === true)).toBe(true);

    setVisibility("visible");
    await vi.advanceTimersByTimeAsync(500);
    expect((await moves).every((result) => result.ok)).toBe(true);
    expect(fetchMock.mock.calls.slice(2).map(sentIDs)).toEqual([[1, 2, 3, 4, 5, 6], [7]]);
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
});
