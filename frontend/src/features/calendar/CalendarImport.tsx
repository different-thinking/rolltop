/**
 * File overview: Every event of an opened calendar file into one calendar, in
 * one go: the reader picks the calendar and presses once. The server then enters
 * them one after the other (backend/web/calendar_import.go) and goes on when the
 * app is left; this page watches (useCalendarImport) and marks what is in.
 */

import { useEffect, useRef, useState } from "react";
import { api } from "../../api";
import type { AddToast, DatePrefs } from "../../appTypes";
import type { CalendarImportEvent, CalendarImportStatus, CalendarSummary, MessageCalendarEvent } from "../../types";
import { Icon } from "../../components/Icon";
import { messageFromError } from "../../lib/errors";
import { newRequestID } from "../../lib/requestID";
import { prefillFor } from "../mail/MessageCalendarCard";
import type { AddedEvent } from "../mail/MessageCalendarCard";
import { eventCount, ImportOutcome, ImportProgress, outcomeText } from "./CalendarImportReport";
import { useCalendarImport } from "./useCalendarImport";

/** mirroredFor is how far back the server knows what a calendar holds: what
 * ended earlier leaves its copy, and a second import no longer finds it. */
const mirroredFor = 365 * 24 * 60 * 60 * 1000;

/** FileEvent is an event with its place in the file. */
export type FileEvent = { index: number; event: MessageCalendarEvent };

/** importEvent is the event as it is entered: what the dialog would submit if
 * the reader saved it unchanged, so without the guests, who are the
 * organizer's. An event needs a title, and the file may hold one without. */
export function importEvent({ index, event }: FileEvent): CalendarImportEvent {
  const prefill = prefillFor(event);
  return {
    index,
    summary: (prefill.summary || "").trim() || "(no title)",
    description: prefill.description || "",
    location: (prefill.location || "").trim(),
    start_at: prefill.start.toISOString(),
    end_at: prefill.end.toISOString(),
    all_day: Boolean(prefill.allDay)
  };
}

export function CalendarImport({
  events,
  csrf,
  datePrefs,
  addToast,
  onAdded,
  onRunningChange
}: {
  /** events are the ones still to be added; an added one leaves the list. */
  events: FileEvent[];
  csrf: string;
  datePrefs?: DatePrefs;
  addToast: AddToast;
  onAdded: (index: number, added: AddedEvent) => void;
  /** onRunningChange is told of any running import, whoever started it: it may
   * be entering the events of this very file. */
  onRunningChange: (running: boolean) => void;
}) {
  const [calendars, setCalendars] = useState<CalendarSummary[] | null>(null);
  const [problem, setProblem] = useState("");
  const [calendarID, setCalendarID] = useState(0);
  const { status, lost, start, stop, dismiss } = useCalendarImport();
  /** own is the import started here. Any other is only shown. */
  const [own, setOwn] = useState<{ id: string; calendarName: string; events: FileEvent[]; started: boolean } | null>(null);
  const [outcome, setOutcome] = useState<{ status: CalendarImportStatus; lost: boolean } | null>(null);
  const [refusal, setRefusal] = useState("");
  /** marked is how many of the own import's events the page was told of. */
  const marked = useRef(0);
  /** The events refused so far, the latest last. They wait behind the others,
   * or three that are at fault themselves would end every attempt. */
  const refusedBefore = useRef(new Set<number>());
  const mounted = useRef(true);

  const load = async () => {
    setProblem("");
    try {
      const writable = (await api.calendars()).calendars.filter((item) => item.can_write && item.listed);
      if (!mounted.current) return;
      setCalendars(writable);
      // With several, the reader names one: a hundred events in the wrong
      // calendar are taken out one by one.
      if (writable.length === 1) setCalendarID(writable[0].id);
    } catch (err) {
      if (mounted.current) setProblem(messageFromError(err));
    }
  };

  useEffect(() => {
    mounted.current = true;
    void load();
    return () => {
      mounted.current = false;
    };
    // Read once per file; the list does not depend on anything drawn here.
  }, []);

  const target = calendars?.find((item) => item.id === calendarID);

  const begin = async () => {
    if (own || !target) return;
    const queue = [
      ...events.filter(({ index }) => !refusedBefore.current.has(index)),
      ...Array.from(refusedBefore.current).flatMap((index) => events.filter((item) => item.index === index))
    ];
    const id = newRequestID();
    marked.current = 0;
    setOutcome(null);
    setRefusal("");
    setOwn({ id, calendarName: target.name || "your calendar", events: queue, started: false });
    try {
      await start(csrf, {
        id,
        calendar_id: target.id,
        time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone || "",
        events: queue.map(importEvent)
      });
      setOwn((current) => (current?.id === id ? { ...current, started: true } : current));
    } catch (err) {
      if (!mounted.current) return;
      setOwn(null);
      setRefusal(messageFromError(err));
    }
  };

  const mine = own ? [status, lost].find((item) => item?.id === own.id) : undefined;
  useEffect(() => {
    if (!own || !mine) return;
    for (const entry of mine.entered.slice(marked.current)) {
      const item = own.events.find(({ index }) => index === entry.index);
      if (item) onAdded(entry.index, { calendarName: own.calendarName, start: importEvent(item).start_at, existing: entry.existing });
    }
    marked.current = mine.entered.length;
    const gone = mine === lost;
    // Not before the start was answered: until then it may be sent again, and
    // the server has to know the import it names.
    if (!own.started || (mine.running && !gone)) return;
    for (const { index } of mine.failures) {
      refusedBefore.current.delete(index);
      refusedBefore.current.add(index);
    }
    setOwn(null);
    setOutcome({ status: mine, lost: gone });
    if (!gone && mine.entered.length === own.events.length) addToast(outcomeText(mine, 0), "success");
    // Told here, it need not be told again in the calendar.
    void dismiss(csrf, mine.id).catch(() => undefined);
  }, [mine, lost, own, csrf, addToast, dismiss, onAdded]);

  /** other is an import this page did not start: of another file, or of this one
   * before the page was loaded again. */
  const other = own || status?.id === outcome?.status.id ? null : status;
  const busy = own !== null || Boolean(other?.running);
  useEffect(() => {
    onRunningChange(busy);
  }, [busy, onRunningChange]);
  const blocked = Boolean(other?.running);
  useEffect(() => {
    // What the refusal asked the reader to wait for is over.
    if (blocked) return () => setRefusal("");
  }, [blocked]);
  const running = mine || other;
  const repeating = events.filter(({ event }) => event.recurring).length;
  const old = events.filter(({ event }) => prefillFor(event).end.getTime() < Date.now() - mirroredFor).length;
  const failures = (outcome?.status.failures || []).filter((failure) => events.some(({ index }) => index === failure.index));

  return (
    <div className="calendar-import">
      {events.length > 0 || busy ? (
        <>
          <div className="calendar-import-form">
            <label htmlFor="calendar-import-calendar">Add all to</label>
            <select
              id="calendar-import-calendar"
              value={calendarID}
              disabled={!calendars || busy}
              onChange={(change) => setCalendarID(Number(change.target.value))}
            >
              {calendarID === 0 ? (
                <option value={0} disabled>
                  {calendars || problem ? "Choose a calendar…" : "Loading calendars…"}
                </option>
              ) : null}
              {(calendars || []).map((item) => (
                <option key={item.id} value={item.id}>
                  {item.name}
                  {item.connection_email ? ` — ${item.connection_email}` : ""}
                </option>
              ))}
            </select>
            {busy ? (
              <button
                className="secondary"
                type="button"
                disabled={!running || running.stopping}
                onClick={(click) => {
                  // The second click of a double click on the button that was
                  // here a moment ago is not meant for this one.
                  if (click.detail > 1 || !running) return;
                  void stop(csrf, running.id).catch((err) => addToast(messageFromError(err), "error"));
                }}
              >
                <Icon name="close" />
                {running?.stopping ? "Stopping…" : "Stop"}
              </button>
            ) : (
              <button type="button" disabled={!target} onClick={() => void begin()}>
                <Icon name="add" />
                Add {eventCount(events.length)}
              </button>
            )}
          </div>
          {target && !target.selected ? (
            <p className="muted">This calendar is switched off in the calendar view. Switch it on there to see the events.</p>
          ) : null}
          {repeating > 0 && !busy ? (
            <p className="muted">
              {repeating === 1 ? "1 event repeats" : `${repeating} events repeat`}. Only the first date of each is added.
            </p>
          ) : null}
          {old > 0 && !busy ? (
            <p className="muted">
              {old === 1
                ? "1 event ended over a year ago. Adding this file again later could enter it twice."
                : `${old} events ended over a year ago. Adding this file again later could enter them twice.`}
            </p>
          ) : null}
        </>
      ) : null}
      {own ? (
        <ImportProgress
          done={mine ? mine.entered.length + mine.failures.length : 0}
          total={own.events.length}
          hint="This goes on when you leave the app. The calendar shows how it ended."
        />
      ) : null}
      {other?.running ? (
        <ImportProgress
          done={other.entered.length + other.failures.length}
          total={other.total}
          hint={`Events of a file are being added to ${other.calendar_name || "your calendar"}.`}
        />
      ) : null}
      {other && !other.running ? (
        <ImportOutcome
          status={other}
          left={other.total - other.entered.length}
          again="Add that file again to go on."
          datePrefs={datePrefs}
          onDismiss={() => void dismiss(csrf, other.id).catch((err) => addToast(messageFromError(err), "error"))}
        />
      ) : null}
      {refusal ? (
        <div className="error" role="alert">
          The events could not be added: {refusal}
        </div>
      ) : null}
      {problem ? (
        <div className="error" role="alert">
          Your calendars could not be loaded: {problem}{" "}
          <button className="secondary" type="button" onClick={() => void load()}>
            Try again
          </button>
        </div>
      ) : null}
      {outcome ? (
        <ImportOutcome
          status={outcome.status}
          lost={outcome.lost}
          left={events.length}
          failures={failures}
          again="Press the button again to go on."
          datePrefs={datePrefs}
        />
      ) : null}
    </div>
  );
}
