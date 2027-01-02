import { afterEach, expect, it, vi } from "vitest";
import { api } from "./api";

afterEach(() => vi.unstubAllGlobals());

// An answer from before the start knows no import, and the page would take the
// one it is watching for lost.
it("asks for the import each time, also while a question is under way", async () => {
  const answers: ((running: boolean) => void)[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(
      () =>
        new Promise<Response>((resolve) =>
          answers.push((running) =>
            resolve(
              new Response(JSON.stringify({ import: running ? { id: "one" } : null }), {
                headers: { "Content-Type": "application/json" }
              })
            )
          )
        )
    )
  );
  const before = api.calendarImport();
  const after = api.calendarImport();
  expect(answers).toHaveLength(2);
  answers[1](true);
  expect((await after).import?.id).toBe("one");
  answers[0](false);
  expect((await before).import).toBeNull();
});
