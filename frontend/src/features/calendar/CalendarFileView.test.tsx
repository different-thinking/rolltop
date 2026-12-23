import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { MessageCalendar } from "../../types";

const mocks = vi.hoisted(() => ({
  readCalendarFile: vi.fn(),
  loadAndroidSharedFiles: vi.fn()
}));

vi.mock("../../api", async (original) => ({
  ...(await original<typeof import("../../api")>()),
  api: { readCalendarFile: mocks.readCalendarFile }
}));
vi.mock("../../lib/androidNative", async (original) => ({
  ...(await original<typeof import("../../lib/androidNative")>()),
  loadAndroidSharedFiles: mocks.loadAndroidSharedFiles
}));

import { SharedFileTooLargeError } from "../../lib/androidNative";
import { CalendarFileView } from "./CalendarFileView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const review: MessageCalendar = {
  method: "REQUEST",
  can_add: true,
  events: Array.from({ length: 7 }, (_, index) => ({
    uid: `u${index}`,
    summary: `Review ${index}`,
    start_at: "2026-11-24T13:00:00Z",
    end_at: "2026-11-24T14:00:00Z",
    all_day: false,
    attendees: [],
    in_calendars: []
  }))
};

let host: HTMLDivElement;
let root: Root;

async function open(search: string, csrf = "token") {
  await act(async () => {
    root.render(<CalendarFileView csrf={csrf} search={search} navigate={() => undefined} addToast={() => 0} />);
  });
}

function button(label: string): HTMLButtonElement | undefined {
  return Array.from(host.querySelectorAll("button")).find((item) => item.textContent === label);
}

beforeEach(() => {
  mocks.readCalendarFile.mockReset();
  mocks.loadAndroidSharedFiles.mockReset();
  host = document.createElement("div");
  document.body.append(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  host.remove();
});

describe("an opened calendar file", () => {
  it("reads what the app handed over and offers every event for the calendar", async () => {
    const file = new File(["BEGIN:VCALENDAR"], "termin.ics");
    mocks.loadAndroidSharedFiles.mockResolvedValue([file]);
    mocks.readCalendarFile.mockResolvedValue(review);
    await open("?android_share=session");
    expect(mocks.loadAndroidSharedFiles).toHaveBeenCalledWith("session", 1 << 20);
    expect(mocks.readCalendarFile).toHaveBeenCalledWith("token", file);
    expect(host.textContent).toContain("termin.ics");
    expect(host.textContent).toContain("Review 6");
    expect(Array.from(host.querySelectorAll("button")).filter((item) => item.textContent === "Add to calendar")).toHaveLength(7);

    // The parameter leaves the address bar once the file is read.
    await open("");
    expect(host.textContent).toContain("Review 6");
  });

  it("keeps what it read when the CSRF token changes", async () => {
    mocks.loadAndroidSharedFiles.mockResolvedValue([new File(["x"], "termin.ics")]);
    mocks.readCalendarFile.mockResolvedValue(review);
    await open("?android_share=session");
    await open("", "another token");
    expect(mocks.loadAndroidSharedFiles).toHaveBeenCalledTimes(1);
    expect(host.querySelector('[role="alert"]')).toBeNull();
  });

  it("asks for a calendar only when an event could be added", async () => {
    mocks.loadAndroidSharedFiles.mockResolvedValue([new File(["x"], "termin.ics")]);
    mocks.readCalendarFile.mockResolvedValue({ ...review, can_add: false });
    await open("?android_share=session");
    expect(host.textContent).toContain("There is no calendar to add this to");

    await act(async () => root.unmount());
    root = createRoot(host);
    mocks.readCalendarFile.mockResolvedValue({ ...review, method: "CANCEL", can_add: false });
    await open("?android_share=session");
    expect(host.textContent).toContain("Cancelled");
    expect(host.textContent).not.toContain("There is no calendar to add this to");
  });

  it("reads each event under the method of its own object", async () => {
    mocks.loadAndroidSharedFiles.mockResolvedValue([new File(["x"], "termine.ics")]);
    const [first, second, third] = review.events;
    mocks.readCalendarFile.mockResolvedValue({
      can_add: true,
      events: [{ ...first, method: "REQUEST" }, { ...second, method: "REPLY" }, { ...third, method: "CANCEL" }]
    });
    await open("?android_share=session");
    expect(Array.from(host.querySelectorAll(".message-calendar-kind")).map((item) => item.textContent)).toEqual([
      "Invitation",
      "Answer",
      "Cancelled"
    ]);
    expect(Array.from(host.querySelectorAll("button")).filter((item) => item.textContent === "Add to calendar")).toHaveLength(1);
  });

  it("asks for the file when the app no longer has it", async () => {
    mocks.loadAndroidSharedFiles.mockRejectedValue(new Error("gone"));
    await open("?android_share=session");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("no longer available");
    expect(button("Choose a file")).toBeDefined();
    expect(mocks.readCalendarFile).not.toHaveBeenCalled();
  });

  it("keeps the file for another attempt when the server could not be asked", async () => {
    mocks.loadAndroidSharedFiles.mockResolvedValue([new File(["x"], "termin.ics")]);
    mocks.readCalendarFile.mockRejectedValueOnce(new TypeError("Failed to fetch")).mockResolvedValueOnce(review);
    await open("?android_share=session");
    expect(host.querySelector('[role="alert"]')).not.toBeNull();
    await act(async () => button("Try again")?.click());
    expect(host.querySelector('[role="alert"]')).toBeNull();
    expect(host.textContent).toContain("Review 0");
  });

  it("does not send a file the server would refuse for its size", async () => {
    mocks.loadAndroidSharedFiles.mockResolvedValue([new File(["a".repeat((1 << 20) + 1)], "big.ics")]);
    await open("?android_share=session");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("too large");
    expect(mocks.readCalendarFile).not.toHaveBeenCalled();
  });

  it("says so when the app holds a file that is too large", async () => {
    mocks.loadAndroidSharedFiles.mockRejectedValue(new SharedFileTooLargeError("too large"));
    await open("?android_share=session");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("too large");
    expect(mocks.readCalendarFile).not.toHaveBeenCalled();
  });
});
