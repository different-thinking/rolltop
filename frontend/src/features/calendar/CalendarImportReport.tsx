/**
 * File overview: How an import of a calendar file is going and how it ended,
 * as the file's own page shows it (CalendarImport) and as a notice wherever else
 * the reader looks for it: in the calendar, and on the file page once the file
 * itself is gone (CalendarImportNotice).
 */

import { useEffect, useRef } from "react";
import type { AddToast, DatePrefs } from "../../appTypes";
import type { CalendarImportStatus } from "../../types";
import { messageFromError } from "../../lib/errors";
import { eventWhen } from "../mail/MessageCalendarCard";
import { useCalendarImport } from "./useCalendarImport";

export function eventCount(count: number): string {
  return count === 1 ? "1 event" : `${count} events`;
}

/** outcomeText sums an import up. left is how many events are not in the
 * calendar yet. */
export function outcomeText(status: CalendarImportStatus, left: number): string {
  const existing = status.entered.filter((entry) => entry.existing).length;
  const parts = [`${eventCount(status.entered.length - existing)} added to ${status.calendar_name || "your calendar"}.`];
  if (existing > 0) parts.push(existing === 1 ? "1 was already there." : `${existing} were already there.`);
  if (left > 0) parts.push(`${eventCount(left)} not added yet.`);
  return parts.join(" ");
}

export function ImportProgress({ done, total, hint }: { done: number; total: number; hint: string }) {
  return (
    // No live region: it would be read out for every single event.
    <div className="calendar-import-progress">
      <progress aria-label="Adding the events" value={done} max={total} />
      <span>
        {done} of {total}. {hint}
      </span>
    </div>
  );
}

export function ImportOutcome({
  status,
  lost,
  left,
  failures = status.failures,
  again,
  datePrefs,
  onDismiss
}: {
  status: CalendarImportStatus;
  /** lost says that the server stopped answering with the import while it was
   * running, and nothing tells why. */
  lost?: boolean;
  left: number;
  failures?: CalendarImportStatus["failures"];
  /** again is how the reader goes on with the events that are left. */
  again: string;
  datePrefs?: DatePrefs;
  onDismiss?: () => void;
}) {
  const locale = datePrefs?.date_locale?.trim() || undefined;
  const bad = failures.length > 0 || Boolean(lost);
  return (
    <div className={bad ? "error" : "calendar-import-outcome"} role={bad ? "alert" : "status"}>
      {lost ? (
        <p>
          The server was restarted or began another import, so this page does not know how this one ended. {again} What is
          already there is not added twice.
        </p>
      ) : (
        <p>{outcomeText(status, left)}</p>
      )}
      {!lost && status.gave_up && left > failures.length ? (
        <p>3 events in a row were refused, so the rest was not tried. {again}</p>
      ) : null}
      {failures.length > 0 ? (
        <ul>
          {failures.map((failure) => (
            <li key={failure.index}>
              {failure.summary}, {eventWhen({ ...failure, attendees: [], in_calendars: [] }, locale)}: {failure.reason}
            </li>
          ))}
        </ul>
      ) : null}
      {onDismiss ? (
        <button className="secondary" type="button" onClick={onDismiss}>
          Dismiss
        </button>
      ) : null}
    </div>
  );
}

const openAgain = "Open the file again to go on.";

export function CalendarImportNotice({
  csrf,
  datePrefs,
  addToast,
  onEnded
}: {
  csrf: string;
  datePrefs?: DatePrefs;
  addToast: AddToast;
  /** onEnded is told when an import this page watched is over. */
  onEnded?: () => void;
}) {
  const { status, lost, stop, dismiss } = useCalendarImport();
  const running = Boolean(status?.running);
  const wasRunning = useRef(false);
  const ended = useRef(onEnded);
  ended.current = onEnded;
  useEffect(() => {
    if (wasRunning.current && !running) ended.current?.();
    wasRunning.current = running;
  }, [running]);

  const shown = status || lost;
  if (!shown) return null;
  const report = (err: unknown) => addToast(messageFromError(err), "error");
  return (
    <div className="calendar-import calendar-import-notice">
      {shown.running && shown === status ? (
        <>
          <div className="calendar-import-form">
            <span>
              Adding {eventCount(shown.total)} to {shown.calendar_name || "your calendar"}
            </span>
            <button
              className="secondary"
              type="button"
              disabled={shown.stopping}
              onClick={() => void stop(csrf, shown.id).catch(report)}
            >
              {shown.stopping ? "Stopping…" : "Stop"}
            </button>
          </div>
          <ImportProgress
            done={shown.entered.length + shown.failures.length}
            total={shown.total}
            hint="This goes on when you leave the app."
          />
        </>
      ) : (
        <ImportOutcome
          status={shown}
          lost={shown === lost}
          left={shown.total - shown.entered.length}
          again={openAgain}
          datePrefs={datePrefs}
          onDismiss={() => void dismiss(csrf, shown.id).catch(report)}
        />
      )}
    </div>
  );
}
