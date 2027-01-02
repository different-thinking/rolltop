/**
 * File overview: Every event of an opened calendar file into one calendar, in
 * one go: the reader picks the calendar, presses once, and the events are
 * created one after the other through the ordinary create route.
 *
 * The browser walks the list rather than the server, because a file of a
 * hundred events is a hundred calls to the provider: this way it can be watched
 * and stopped, and no single request lasts for minutes. What was entered before
 * an interruption stays, leaves the list, and is not entered a second time
 * (`skip_existing`).
 */

import { useEffect, useRef, useState } from "react";
import { api } from "../../api";
import type { AddToast, DatePrefs } from "../../appTypes";
import type { CalendarEventInput, CalendarSummary, MessageCalendarEvent } from "../../types";
import { Icon } from "../../components/Icon";
import { messageFromError } from "../../lib/errors";
import { eventWhen, prefillFor } from "../mail/MessageCalendarCard";
import type { AddedEvent } from "../mail/MessageCalendarCard";

/** giveUpAfter ends an import once this many events in a row were refused: one
 * may be at fault itself, several mean the connection or the calendar is. */
const giveUpAfter = 3;

/** FileEvent is an event with its place in the file. */
export type FileEvent = { index: number; event: MessageCalendarEvent };

type Failure = { index: number; title: string; when: string; reason: string };
type Outcome = { calendarName: string; added: number; existing: number; failures: Failure[]; left: number };

/** importInput is the event as it is entered: what the dialog would submit if
 * the reader saved it unchanged, so without the guests, who are the
 * organizer's. An event needs a title, and the file may hold one without. */
export function importInput(event: MessageCalendarEvent, calendarID: number): CalendarEventInput {
  const prefill = prefillFor(event);
  return {
    calendar_id: calendarID,
    summary: (prefill.summary || "").trim() || "(no title)",
    description: prefill.description || "",
    location: (prefill.location || "").trim(),
    start_at: prefill.start.toISOString(),
    end_at: prefill.end.toISOString(),
    all_day: Boolean(prefill.allDay),
    time_zone: Intl.DateTimeFormat().resolvedOptions().timeZone || "",
    attendees: [],
    skip_existing: true
  };
}

function eventCount(count: number): string {
  return count === 1 ? "1 event" : `${count} events`;
}

function outcomeText(outcome: Outcome): string {
  const parts = [`${eventCount(outcome.added)} added to ${outcome.calendarName}.`];
  if (outcome.existing > 0) {
    parts.push(outcome.existing === 1 ? "1 was already there." : `${outcome.existing} were already there.`);
  }
  if (outcome.left > 0) parts.push(`${eventCount(outcome.left)} not added yet.`);
  return parts.join(" ");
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
  onRunningChange: (running: boolean) => void;
}) {
  const [calendars, setCalendars] = useState<CalendarSummary[] | null>(null);
  const [problem, setProblem] = useState("");
  const [calendarID, setCalendarID] = useState(0);
  const [progress, setProgress] = useState<{ done: number; total: number } | null>(null);
  const [outcome, setOutcome] = useState<Outcome | null>(null);
  const stop = useRef(false);
  const running = useRef(false);
  const mounted = useRef(true);
  /** The token now, not the one the import started with. */
  const csrfRef = useRef(csrf);
  csrfRef.current = csrf;
  const locale = datePrefs?.date_locale?.trim() || undefined;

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
      stop.current = true;
    };
    // Read once per file; the list does not depend on anything drawn here.
  }, []);

  const target = calendars?.find((item) => item.id === calendarID);

  const start = async () => {
    if (running.current || !target) return;
    running.current = true;
    stop.current = false;
    const queue = events;
    const result: Outcome = { calendarName: target.name || "your calendar", added: 0, existing: 0, failures: [], left: 0 };
    setOutcome(null);
    setProgress({ done: 0, total: queue.length });
    onRunningChange(true);
    let refused = 0;
    for (const [place, { index, event }] of queue.entries()) {
      if (stop.current || refused >= giveUpAfter) break;
      try {
        const data = await api.createCalendarEvent(csrfRef.current, importInput(event, target.id));
        refused = 0;
        if (data.existing) result.existing++;
        else result.added++;
        onAdded(index, { calendarName: result.calendarName, start: data.event.start_at, existing: data.existing });
      } catch (err) {
        refused++;
        result.failures.push({
          index,
          title: event.summary || "(no title)",
          when: eventWhen(event, locale),
          reason: messageFromError(err)
        });
      }
      if (mounted.current) setProgress({ done: place + 1, total: queue.length });
    }
    result.left = queue.length - result.added - result.existing;
    running.current = false;
    if (!mounted.current) {
      // The page is gone and with it the place that would say where it ended.
      addToast(`The import was stopped. ${outcomeText(result)}`, "error");
      return;
    }
    setProgress(null);
    setOutcome(result);
    onRunningChange(false);
    if (result.left === 0) addToast(outcomeText(result), "success");
  };

  const repeating = events.filter(({ event }) => event.recurring).length;

  return (
    <div className="calendar-import">
      {events.length > 0 || progress ? (
        <>
          <div className="calendar-import-form">
            <label htmlFor="calendar-import-calendar">Add all to</label>
            <select
              id="calendar-import-calendar"
              value={calendarID}
              disabled={!calendars || progress !== null}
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
            {progress ? (
              <button className="secondary" type="button" onClick={() => (stop.current = true)}>
                <Icon name="close" />
                Stop
              </button>
            ) : (
              <button type="button" disabled={!target} onClick={() => void start()}>
                <Icon name="add" />
                Add {eventCount(events.length)}
              </button>
            )}
          </div>
          {target && !target.selected ? (
            <p className="muted">This calendar is switched off in the calendar view. Switch it on there to see the events.</p>
          ) : null}
          {repeating > 0 && !progress ? (
            <p className="muted">
              {repeating === 1 ? "1 event repeats" : `${repeating} events repeat`}. Only the first date of each is added.
            </p>
          ) : null}
        </>
      ) : null}
      {progress ? (
        <div className="calendar-import-progress" role="status">
          <progress value={progress.done} max={progress.total} />
          <span>
            {progress.done} of {progress.total}. Keep this page open until it is done.
          </span>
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
        <div className={outcome.failures.length > 0 ? "error" : "calendar-import-outcome"} role={outcome.failures.length > 0 ? "alert" : "status"}>
          <p>{outcomeText(outcome)}</p>
          {outcome.failures.length > 0 ? (
            <ul>
              {outcome.failures.map((failure) => (
                <li key={failure.index}>
                  {failure.title}, {failure.when}: {failure.reason}
                </li>
              ))}
            </ul>
          ) : null}
        </div>
      ) : null}
    </div>
  );
}
