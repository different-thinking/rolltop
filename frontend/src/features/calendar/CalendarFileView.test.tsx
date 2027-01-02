import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { CalendarEventInput, MessageCalendar } from "../../types";

const mocks = vi.hoisted(() => ({
  readCalendarFile: vi.fn(),
  calendars: vi.fn(),
  createCalendarEvent: vi.fn(),
  loadAndroidSharedFiles: vi.fn()
}));

vi.mock("../../api", async (original) => ({
  ...(await original<typeof import("../../api")>()),
  api: {
    readCalendarFile: mocks.readCalendarFile,
    calendars: mocks.calendars,
    createCalendarEvent: mocks.createCalendarEvent
  }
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

const work = { id: 1, name: "Work", connection_email: "me@example.test", can_write: true, listed: true, selected: true };
const home = { ...work, id: 2, name: "Home" };

/** collections is a year of all-day events, the shape of a city's bin calendar. */
const collections: MessageCalendar = {
  method: "PUBLISH",
  can_add: true,
  events: Array.from({ length: 134 }, (_, index) => ({
    uid: `c${index}`,
    summary: `Collection ${index}`,
    location: "Hof 5",
    start_at: new Date(Date.UTC(2026, 11, 21 + index)).toISOString(),
    end_at: new Date(Date.UTC(2026, 11, 22 + index)).toISOString(),
    all_day: true,
    attendees: [{ email: "guest@example.test" }],
    in_calendars: []
  }))
};

let host: HTMLDivElement;
let root: Root;
const addToast = vi.fn(() => 0);

async function open(search: string, csrf = "token") {
  await act(async () => {
    root.render(<CalendarFileView csrf={csrf} search={search} navigate={() => undefined} addToast={addToast} />);
  });
}

async function openFile(calendar: MessageCalendar) {
  mocks.loadAndroidSharedFiles.mockResolvedValue([new File(["x"], "abfall.ics")]);
  mocks.readCalendarFile.mockResolvedValue(calendar);
  await open("?android_share=session");
}

async function choose(calendarID: number) {
  const select = host.querySelector<HTMLSelectElement>("#calendar-import-calendar")!;
  await act(async () => {
    select.value = String(calendarID);
    select.dispatchEvent(new Event("change", { bubbles: true }));
  });
}

async function press(label: string) {
  await act(async () => button(label)?.click());
}

const created = (input: CalendarEventInput) => ({ event: { start_at: input.start_at } });

function button(label: string): HTMLButtonElement | undefined {
  return Array.from(host.querySelectorAll("button")).find((item) => item.textContent === label);
}

beforeEach(() => {
  mocks.readCalendarFile.mockReset();
  mocks.loadAndroidSharedFiles.mockReset();
  mocks.calendars.mockReset().mockResolvedValue({ calendars: [work, home] });
  mocks.createCalendarEvent.mockReset().mockImplementation(async (_csrf: string, input: CalendarEventInput) => created(input));
  addToast.mockClear();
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

describe("adding a whole calendar file", () => {
  it("adds every event to the calendar the reader chose", async () => {
    await openFile(collections);
    // A few to recognize the file by, and not a page of 134 cards.
    expect(host.querySelectorAll(".message-calendar-event")).toHaveLength(10);
    // Which calendar is the reader's to say before anything is entered.
    expect(button("Add 134 events")?.disabled).toBe(true);
    await choose(2);
    await press("Add 134 events");

    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(134);
    const inputs = mocks.createCalendarEvent.mock.calls.map((call) => call[1] as CalendarEventInput);
    expect(new Set(inputs.map((input) => input.calendar_id))).toEqual(new Set([2]));
    expect(inputs[0]).toMatchObject({
      summary: "Collection 0",
      location: "Hof 5",
      start_at: "2026-12-21T00:00:00.000Z",
      end_at: "2026-12-22T00:00:00.000Z",
      all_day: true,
      attendees: [],
      skip_existing: true
    });
    expect(host.textContent).toContain("134 events added to Home.");
    expect(host.textContent).toContain("Added to Home");
    expect(button("Add to calendar")).toBeUndefined();

    await press("Show all 134 events");
    expect(host.querySelectorAll(".message-calendar-event")).toHaveLength(134);
    expect(button("Add to calendar")).toBeUndefined();
  });

  it("offers only calendars an event can go into, and takes the only one", async () => {
    mocks.calendars.mockResolvedValue({
      calendars: [work, { ...home, can_write: false }, { ...home, id: 3, listed: false }]
    });
    await openFile(collections);
    const options = Array.from(host.querySelectorAll("#calendar-import-calendar option")).map((item) => item.textContent);
    expect(options).toEqual(["Work — me@example.test"]);
    expect(button("Add 134 events")?.disabled).toBe(false);
  });

  it("says what the calendar held already", async () => {
    mocks.createCalendarEvent.mockImplementation(async (_csrf: string, input: CalendarEventInput) => ({
      ...created(input),
      existing: input.summary !== "Collection 7"
    }));
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.textContent).toContain("1 event added to Work. 133 were already there.");
    expect(host.textContent).toContain("Already in Work");
  });

  it("goes past a refused event and offers it again", async () => {
    mocks.createCalendarEvent.mockImplementation(async (_csrf: string, input: CalendarEventInput) => {
      if (input.summary === "Collection 3") throw new Error("Google refused it");
      return created(input);
    });
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(134);
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("133 events added to Work. 1 event not added yet.");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("Collection 3");

    mocks.createCalendarEvent.mockClear();
    await press("Add 1 event");
    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(1);
  });

  it("gives up when nothing gets through, and goes on from there", async () => {
    mocks.createCalendarEvent.mockImplementation(async (_csrf: string, input: CalendarEventInput) => {
      if (mocks.createCalendarEvent.mock.calls.length > 40) throw new Error("no connection");
      return created(input);
    });
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(43);
    expect(host.textContent).toContain("40 events added to Work. 94 events not added yet.");
    expect(host.textContent).toContain("3 events in a row were refused, so the rest was not tried.");
    expect(button("Add 94 events")?.disabled).toBe(false);
  });

  it("gets past events that are refused every time", async () => {
    const faulty = ["Collection 0", "Collection 1", "Collection 2", "Collection 3"];
    const asked = () => mocks.createCalendarEvent.mock.calls.map((call) => (call[1] as CalendarEventInput).summary);
    mocks.createCalendarEvent.mockImplementation(async (_csrf: string, input: CalendarEventInput) => {
      if (faulty.includes(input.summary)) throw new Error("refused");
      return created(input);
    });
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(3);

    await press("Add 134 events");
    expect(host.textContent).toContain("130 events added to Work. 4 events not added yet.");

    // The one that waited longest comes first, so none is left untried.
    mocks.createCalendarEvent.mockClear();
    await press("Add 4 events");
    expect(asked()).toEqual(["Collection 3", "Collection 0", "Collection 1"]);
    mocks.createCalendarEvent.mockClear();
    await press("Add 4 events");
    expect(asked()[0]).toBe("Collection 2");
  });

  it("counts an event the reader added from its card afterwards", async () => {
    mocks.createCalendarEvent.mockImplementation(async (_csrf: string, input: CalendarEventInput) => {
      if (input.summary === "Collection 3" && input.skip_existing) throw new Error("Google refused it");
      return created(input);
    });
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("1 event not added yet.");
    await press("Add to calendar");
    const save = Array.from(document.querySelectorAll("button")).find((item) => item.textContent === "Save")!;
    await act(async () => save.click());
    expect(host.querySelector('[role="alert"]')).toBeNull();
    expect(host.textContent).not.toContain("not added yet");
  });

  it("does not open an event's dialog over a running import", async () => {
    await openFile(collections);
    await choose(1);
    const lists: (() => void)[] = [];
    mocks.calendars.mockImplementation(() => new Promise((resolve) => lists.push(() => resolve({ calendars: [work, home] }))));
    mocks.createCalendarEvent.mockImplementation(() => new Promise(() => undefined));
    await press("Add to calendar");
    await press("Add 134 events");
    await act(async () => lists[0]());
    expect(document.querySelector('[role="dialog"]')).toBeNull();
  });

  it("leaves out what a calendar holds and says so", async () => {
    const held = { event_id: 9, calendar_id: 1, calendar_name: "Work", start_at: "2026-12-21T00:00:00Z" };
    await openFile({
      ...collections,
      events: collections.events.map((event, index) => (index < 4 ? { ...event, in_calendars: [held] } : event))
    });
    expect(button("Add 130 events")).toBeDefined();
    expect(host.textContent).toContain("4 events are already in one of your calendars and are not added again.");
  });

  it("leaves a series without its first date to the reader", async () => {
    await openFile({
      ...collections,
      events: collections.events.slice(0, 4).map((event, index) => ({ ...event, recurring: index === 1, first_gone: index === 1 }))
    });
    expect(button("Add 3 events")).toBeDefined();
    expect(host.textContent).toContain("1 repeating event is not added with the others");
    expect(host.textContent).toContain("its first date was moved or cancelled. Adding it enters one date only");
    await choose(1);
    await press("Add 3 events");
    expect(mocks.createCalendarEvent.mock.calls.map((call) => (call[1] as CalendarEventInput).summary)).toEqual([
      "Collection 0",
      "Collection 2",
      "Collection 3"
    ]);
  });

  it("warns of events too old to be found again", async () => {
    const old = { start_at: "2020-01-01T00:00:00Z", end_at: "2020-01-02T00:00:00Z" };
    await openFile({ ...collections, events: collections.events.slice(0, 5).map((event, index) => (index < 2 ? { ...event, ...old } : event)) });
    expect(host.textContent).toContain("2 events ended over a year ago. Adding this file again later could enter them twice.");
  });

  it("stops when the reader says so or leaves the page", async () => {
    const waiting: (() => void)[] = [];
    mocks.createCalendarEvent.mockImplementation(
      (_csrf: string, input: CalendarEventInput) => new Promise((resolve) => waiting.push(() => resolve(created(input))))
    );
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.textContent).toContain("0 of 134");
    expect(button("Choose another file")).toBeUndefined();
    expect(button("Add to calendar")?.disabled).toBe(true);
    // The second click of a double click on Add lands on Stop.
    await act(async () => button("Stop")!.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 2 })));
    expect(button("Stop")?.disabled).toBe(false);
    await press("Stop");
    expect(button("Stopping…")?.disabled).toBe(true);
    await act(async () => waiting[0]());
    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(1);
    expect(host.textContent).toContain("1 event added to Work. 133 events not added yet.");

    await press("Add 133 events");
    await act(async () => root.render(null));
    await act(async () => waiting[1]());
    expect(mocks.createCalendarEvent).toHaveBeenCalledTimes(2);
    expect(addToast).toHaveBeenCalledWith(expect.stringContaining("The import was stopped. 1 event added to Work."), "error");
  });

  it("does not call an import stopped that got to its end", async () => {
    const waiting: (() => void)[] = [];
    mocks.createCalendarEvent.mockImplementation(
      (_csrf: string, input: CalendarEventInput) => new Promise((resolve) => waiting.push(() => resolve(created(input))))
    );
    await openFile({ ...collections, events: collections.events.slice(0, 2) });
    await choose(2);
    await press("Add 2 events");
    await act(async () => waiting[0]());
    await act(async () => root.render(null));
    await act(async () => waiting[1]());
    expect(addToast).toHaveBeenCalledWith("2 events added to Home.", "success");
  });

  it("says that a repeating event is added once", async () => {
    await openFile({ ...collections, events: collections.events.slice(0, 3).map((event, index) => ({ ...event, recurring: index > 0 })) });
    expect(host.textContent).toContain("2 events repeat. Only the first date of each is added.");
  });

  it("leaves a file of one event to the event's own dialog", async () => {
    await openFile({ ...collections, events: collections.events.slice(0, 1) });
    expect(host.querySelector(".calendar-import")).toBeNull();
    expect(button("Add to calendar")).toBeDefined();
  });
});
