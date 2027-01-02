import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { CalendarImportStatus } from "../../types";

const mocks = vi.hoisted(() => ({ calendarImport: vi.fn(), stopCalendarImport: vi.fn(), dismissCalendarImport: vi.fn() }));

vi.mock("../../api", async (original) => ({ ...(await original<typeof import("../../api")>()), api: mocks }));

import { CalendarImportNotice } from "./CalendarImportReport";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const running: CalendarImportStatus = {
  id: "one",
  calendar_id: 2,
  calendar_name: "Home",
  running: true,
  stopping: false,
  gave_up: false,
  dismissed: false,
  total: 2,
  entered: [{ index: 0, existing: false }],
  failures: []
};
const ended = { ...running, running: false, entered: [0, 1].map((index) => ({ index, existing: false })) };

let held: CalendarImportStatus | null;
let host: HTMLDivElement;
let root: Root;
const onEnded = vi.fn();
const addToast = vi.fn(() => 0);

const show = () =>
  act(async () => root.render(<CalendarImportNotice csrf="token" addToast={addToast} onEnded={onEnded} />));
/** comeBack is the reader returning to the app, which asks at once. */
const comeBack = () => act(async () => document.dispatchEvent(new Event("visibilitychange")));
const press = (label: string) =>
  act(async () => Array.from(host.querySelectorAll("button")).find((item) => item.textContent === label)!.click());

beforeEach(() => {
  held = running;
  onEnded.mockClear();
  mocks.calendarImport.mockReset().mockImplementation(async () => ({ import: held }));
  mocks.stopCalendarImport.mockReset().mockImplementation(async () => ({ import: (held = { ...running, stopping: true }) }));
  mocks.dismissCalendarImport.mockReset().mockImplementation(async () => ({ import: (held = { ...held!, dismissed: true }) }));
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
});

describe("the import in the calendar", () => {
  it("has the week read again once the events are in", async () => {
    await show();
    expect(host.textContent).toContain("Adding 2 events to Home");
    expect(host.textContent).toContain("1 of 2");
    expect(onEnded).not.toHaveBeenCalled();
    held = ended;
    await comeBack();
    expect(host.textContent).toContain("2 events added to Home.");
    expect(onEnded).toHaveBeenCalledTimes(1);
    await press("Dismiss");
    await comeBack();
    expect(host.textContent).toBe("");
    expect(onEnded).toHaveBeenCalledTimes(1);
  });

  it("stops it", async () => {
    await show();
    await press("Stop");
    expect(mocks.stopCalendarImport).toHaveBeenCalledWith("token", "one");
    expect(host.textContent).toContain("Stopping…");
    held = { ...running, running: false };
    await comeBack();
    expect(host.textContent).toContain("1 event added to Home. 1 event not added yet.");
  });

  it("does not claim to know how an import ended that the server forgot", async () => {
    await show();
    held = null;
    await comeBack();
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("was restarted or began another import");
    expect(onEnded).toHaveBeenCalledTimes(1);
    await press("Dismiss");
    expect(host.textContent).toBe("");
  });

  it("says nothing of one that was read elsewhere", async () => {
    held = { ...ended, dismissed: true };
    await show();
    expect(host.textContent).toBe("");
  });
});
