import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { CalendarEventInput, CalendarImportEvent, CalendarImportInput, CalendarImportStatus, MessageCalendar } from "../../types";

const mocks = vi.hoisted(() => ({
  readCalendarFile: vi.fn(),
  calendars: vi.fn(),
  createCalendarEvent: vi.fn(),
  calendarImport: vi.fn(),
  startCalendarImport: vi.fn(),
  stopCalendarImport: vi.fn(),
  dismissCalendarImport: vi.fn(),
  loadAndroidSharedFiles: vi.fn()
}));

vi.mock("../../api", async (original) => ({
  ...(await original<typeof import("../../api")>()),
  api: {
    readCalendarFile: mocks.readCalendarFile,
    calendars: mocks.calendars,
    createCalendarEvent: mocks.createCalendarEvent,
    calendarImport: mocks.calendarImport,
    startCalendarImport: mocks.startCalendarImport,
    stopCalendarImport: mocks.stopCalendarImport,
    dismissCalendarImport: mocks.dismissCalendarImport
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

/** server is the import as the server holds it. What it does with an event is
 * up to the test; unless one holds it back, it is through at once. */
const server = {
  job: null as CalendarImportStatus | null,
  queue: [] as CalendarImportEvent[],
  tried: [] as string[],
  held: false,
  enter: (_event: CalendarImportEvent): "added" | "existing" | Error => "added",
  /** work tries the next events, as calendar_import.go does. */
  work(count = Infinity) {
    for (let refused = 0; server.job?.running && count > 0; count--) {
      const event = server.queue.shift()!;
      server.tried.push(event.summary);
      const result = server.enter(event);
      refused = result instanceof Error ? refused + 1 : 0;
      const job: CalendarImportStatus = { ...server.job, entered: [...server.job.entered], failures: [...server.job.failures] };
      if (result instanceof Error) job.failures.push({ ...event, reason: result.message });
      else job.entered.push({ index: event.index, existing: result === "existing" });
      job.gave_up = refused >= 3 && server.queue.length > 0;
      job.running = !job.gave_up && !job.stopping && server.queue.length > 0;
      job.stopping = job.stopping && job.running;
      server.job = job;
    }
  }
};

const running: CalendarImportStatus = {
  id: "earlier",
  calendar_id: 2,
  calendar_name: "Home",
  running: true,
  stopping: false,
  gave_up: false,
  dismissed: false,
  total: 134,
  entered: [{ index: 0, existing: false }],
  failures: []
};

/** comeBack is the reader returning to the app, which asks at once. */
async function comeBack() {
  await act(async () => document.dispatchEvent(new Event("visibilitychange")));
}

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
  Object.assign(server, { job: null, queue: [], tried: [], held: false, enter: () => "added" });
  mocks.calendarImport.mockReset().mockImplementation(async () => ({ import: server.job }));
  mocks.startCalendarImport.mockReset().mockImplementation(async (_csrf: string, input: CalendarImportInput) => {
    server.queue = [...input.events];
    const name = [work, home].find((item) => item.id === input.calendar_id)!.name;
    const total = input.events.length;
    server.job = { ...running, id: input.id, calendar_id: input.calendar_id, calendar_name: name, total, entered: [] };
    if (!server.held) server.work();
    return { import: server.job };
  });
  mocks.stopCalendarImport.mockReset().mockImplementation(async () => {
    server.job = { ...server.job!, stopping: true };
    return { import: server.job };
  });
  mocks.dismissCalendarImport.mockReset().mockImplementation(async () => {
    server.job = { ...server.job!, dismissed: true };
    return { import: server.job };
  });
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

    expect(mocks.startCalendarImport).toHaveBeenCalledTimes(1);
    const input = mocks.startCalendarImport.mock.calls[0][1] as CalendarImportInput;
    expect(input.calendar_id).toBe(2);
    expect(input.events).toHaveLength(134);
    expect(input.events[0]).toEqual({
      index: 0,
      summary: "Collection 0",
      description: "",
      location: "Hof 5",
      start_at: "2026-12-21T00:00:00.000Z",
      end_at: "2026-12-22T00:00:00.000Z",
      all_day: true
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
    server.enter = (event) => (event.summary === "Collection 7" ? "added" : "existing");
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.textContent).toContain("1 event added to Work. 133 were already there.");
    expect(host.textContent).toContain("Already in Work");
  });

  it("goes past a refused event and offers it again", async () => {
    server.enter = (event) => (event.summary === "Collection 3" ? new Error("Google refused it") : "added");
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(server.tried).toHaveLength(134);
    const alert = host.querySelector('[role="alert"]')?.textContent;
    expect(alert).toContain("133 events added to Work. 1 event not added yet.");
    expect(alert).toMatch(/Collection 3, .*2026.* \(all day\): Google refused it/);

    server.tried = [];
    await press("Add 1 event");
    expect(server.tried).toEqual(["Collection 3"]);
  });

  it("offers what is left after the import gave up", async () => {
    server.enter = () => (server.tried.length > 40 ? new Error("no connection") : "added");
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.textContent).toContain("40 events added to Work. 94 events not added yet.");
    expect(host.textContent).toContain("3 events in a row were refused, so the rest was not tried.");
    expect(button("Add 94 events")?.disabled).toBe(false);
  });

  it("gets past events that are refused every time", async () => {
    const faulty = ["Collection 0", "Collection 1", "Collection 2", "Collection 3"];
    server.enter = (event) => (faulty.includes(event.summary) ? new Error("refused") : "added");
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(server.tried).toHaveLength(3);

    await press("Add 134 events");
    expect(host.textContent).toContain("130 events added to Work. 4 events not added yet.");

    // The one that waited longest comes first, so none is left untried.
    server.tried = [];
    await press("Add 4 events");
    expect(server.tried).toEqual(["Collection 3", "Collection 0", "Collection 1"]);
    server.tried = [];
    await press("Add 4 events");
    expect(server.tried[0]).toBe("Collection 2");
  });

  it("counts an event the reader added from its card afterwards", async () => {
    server.enter = (event) => (event.summary === "Collection 3" ? new Error("Google refused it") : "added");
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
    server.held = true;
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
    expect(server.tried).toEqual(["Collection 0", "Collection 2", "Collection 3"]);
  });

  it("warns of events too old to be found again", async () => {
    const old = { start_at: "2020-01-01T00:00:00Z", end_at: "2020-01-02T00:00:00Z" };
    await openFile({ ...collections, events: collections.events.slice(0, 5).map((event, index) => (index < 2 ? { ...event, ...old } : event)) });
    expect(host.textContent).toContain("2 events ended over a year ago. Adding this file again later could enter them twice.");
  });

  it("shows how far the server is, and stops it when the reader says so", async () => {
    server.held = true;
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.textContent).toContain("0 of 134");
    expect(button("Choose another file")).toBeUndefined();
    expect(button("Add to calendar")?.disabled).toBe(true);
    server.work(5);
    await comeBack();
    expect(host.textContent).toContain("5 of 134");
    expect(host.textContent).toContain("Added to Work");

    // The second click of a double click on Add lands on Stop.
    await act(async () => button("Stop")!.dispatchEvent(new MouseEvent("click", { bubbles: true, detail: 2 })));
    expect(mocks.stopCalendarImport).not.toHaveBeenCalled();
    await press("Stop");
    expect(button("Stopping…")?.disabled).toBe(true);
    server.work();
    await comeBack();
    expect(host.textContent).toContain("6 events added to Work. 128 events not added yet.");
    expect(button("Add 128 events")?.disabled).toBe(false);
  });

  it("asks again by itself while the import runs", async () => {
    vi.useFakeTimers();
    try {
      server.held = true;
      await openFile(collections);
      await choose(1);
      await press("Add 134 events");
      // A question that is not answered is not the end of it.
      mocks.calendarImport.mockRejectedValueOnce(new TypeError("Failed to fetch"));
      await act(async () => vi.advanceTimersByTimeAsync(1000));
      expect(host.textContent).toContain("0 of 134");
      server.work();
      await act(async () => vi.advanceTimersByTimeAsync(1000));
      expect(host.textContent).toContain("134 events added to Work.");
      expect(addToast).toHaveBeenCalledWith("134 events added to Work.", "success");
      // Told here, it is not told again in the calendar.
      expect(server.job?.dismissed).toBe(true);
      const asked = mocks.calendarImport.mock.calls.length;
      await act(async () => vi.advanceTimersByTimeAsync(5000));
      expect(mocks.calendarImport).toHaveBeenCalledTimes(asked);
    } finally {
      vi.useRealTimers();
    }
  });

  it("goes on with the rest when the server was restarted meanwhile", async () => {
    server.held = true;
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    server.work(5);
    await comeBack();
    server.job = null;
    await comeBack();
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("The server was restarted");
    expect(button("Add 129 events")?.disabled).toBe(false);
  });

  it("says why an import could not be started", async () => {
    mocks.startCalendarImport.mockRejectedValue(new Error("This calendar is no longer there."));
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("This calendar is no longer there.");
    expect(button("Add 134 events")?.disabled).toBe(false);
  });

  it("takes over an import whose start was not answered", async () => {
    server.held = true;
    const start = mocks.startCalendarImport.getMockImplementation()!;
    mocks.startCalendarImport.mockImplementation(async (...args) => {
      await start(...args);
      throw new Error("502");
    });
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.querySelector('[role="alert"]')).toBeNull();
    expect(host.textContent).toContain("0 of 134");
    server.work();
    await comeBack();
    expect(host.textContent).toContain("134 events added to Work.");
    expect(host.textContent).toContain("Added to Work");
  });

  it("shows the import that is in the way, and forgets the refusal once it is over", async () => {
    mocks.startCalendarImport.mockImplementation(async () => {
      server.job = running;
      throw new Error("Another file is still being added.");
    });
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("Another file is still being added.");
    expect(host.textContent).toContain("1 of 134. Events of a file are being added to Home.");
    await press("Stop");
    expect(mocks.stopCalendarImport).toHaveBeenCalledWith("token", "earlier");
    server.job = { ...running, running: false };
    await comeBack();
    expect(host.textContent).not.toContain("Another file is still being added.");
    expect(button("Add 134 events")?.disabled).toBe(false);
  });

  it("goes on after another import took the place of its own", async () => {
    server.held = true;
    await openFile(collections);
    await choose(1);
    await press("Add 134 events");
    // Entered and read in another window while this one was in the background.
    server.job = { ...running, running: false, dismissed: true };
    await comeBack();
    expect(host.querySelector('[role="alert"]')?.textContent).toContain("or began another import");
    expect(button("Add 134 events")?.disabled).toBe(false);
    expect(button("Choose another file")).toBeDefined();
  });

  it("finds an import again after the app was closed", async () => {
    server.job = running;
    await open("");
    expect(host.textContent).toContain("Adding 134 events to Home");
    expect(host.textContent).toContain("1 of 134");
    server.job = { ...running, running: false, entered: collections.events.map((_, index) => ({ index, existing: false })) };
    await comeBack();
    expect(host.textContent).toContain("134 events added to Home.");
    await press("Dismiss");
    expect(host.querySelector(".calendar-import")).toBeNull();
    await comeBack();
    expect(host.querySelector(".calendar-import")).toBeNull();
  });

  it("does not start a second import beside one that runs", async () => {
    server.job = running;
    await openFile(collections);
    expect(button("Add 134 events")).toBeUndefined();
    expect(host.textContent).toContain("Events of a file are being added to Home.");
    // It may be this very file, so no event is added beside it either.
    expect(button("Add to calendar")?.disabled).toBe(true);
    server.job = { ...running, running: false, gave_up: true };
    await comeBack();
    expect(host.textContent).toContain("1 event added to Home. 133 events not added yet.");
    expect(host.textContent).toContain("Add that file again to go on.");
    expect(button("Add to calendar")?.disabled).toBe(false);
    await choose(1);
    expect(button("Add 134 events")?.disabled).toBe(false);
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
