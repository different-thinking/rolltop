import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { loadAndroidSharedFiles, SharedFileTooLargeError } from "./androidNative";

type Bridge = { addEventListener: (type: string, listener: (event: { data: string }) => void) => void; postMessage: (message: string) => void };
const scope = window as unknown as { RolltopAndroid?: Bridge };
const actions: string[] = [];

beforeEach(() => {
  actions.length = 0;
  const listeners: ((event: { data: string }) => void)[] = [];
  scope.RolltopAndroid = {
    addEventListener: (_, listener) => listeners.push(listener),
    postMessage: (message) => {
      const { requestId, action, shareId } = JSON.parse(message);
      actions.push(action);
      // A provider that does not say how large its file is reports -1.
      const files = [{ name: "a.ics", type: "text/calendar", size: -1, url: `${window.location.origin}/rolltop-native-share/${shareId}/t` }];
      const result = action === "sharedFiles" ? { shareId, files } : null;
      queueMicrotask(() => listeners.forEach((listener) => listener({ data: JSON.stringify({ requestId, ok: true, result }) })));
    }
  };
});

afterEach(() => {
  delete scope.RolltopAndroid;
  vi.unstubAllGlobals();
});

describe("files the Android app hands over", () => {
  it("stops reading at the caller's limit and gives the file back", async () => {
    let served = 0;
    const body = new ReadableStream<Uint8Array>({
      pull(controller) {
        served += 1;
        controller.enqueue(new Uint8Array(600));
        if (served === 100) controller.close();
      }
    });
    vi.stubGlobal("fetch", vi.fn(async () => new Response(body)));
    await expect(loadAndroidSharedFiles("large", 1000)).rejects.toBeInstanceOf(SharedFileTooLargeError);
    expect(served).toBeLessThan(10);
    expect(actions).toContain("releaseShare");
  });
});
