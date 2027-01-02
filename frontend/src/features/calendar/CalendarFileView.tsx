/**
 * File overview: A calendar file the reader opened -- an .ics tapped on the
 * phone, which the Android app hands over the way it hands over a shared
 * attachment -- drawn with the card a mailed invitation gets, so adding one
 * event is the event dialog's Save here too. A file of several is added as a
 * whole above the card (CalendarImport).
 *
 * The file is held by this page alone. A reload, or the app coming back after
 * Android ended it, finds none, and the page then asks for one instead. An import
 * started from it runs on regardless (CalendarImportNotice).
 */

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { api } from "../../api";
import type { AddToast, DatePrefs } from "../../appTypes";
import type { MessageCalendar } from "../../types";
import { Icon } from "../../components/Icon";
import { loadAndroidSharedFiles, SharedFileTooLargeError } from "../../lib/androidNative";
import { messageFromError } from "../../lib/errors";
import { organizerURL } from "../../lib/routes";
import { CalendarCard, offersAdding, takesPlace } from "../mail/MessageCalendarCard";
import type { AddedEvent } from "../mail/MessageCalendarCard";
import { CalendarImport } from "./CalendarImport";
import { CalendarImportNotice } from "./CalendarImportReport";

/** maxCalendarFileBytes is the server's limit (backend/web/calendar_file.go),
 * asked here first because a refused upload may only show as a lost
 * connection. */
const maxCalendarFileBytes = 1 << 20;
const tooLarge = "This calendar file is too large to open.";
/** shownAtFirst bounds the events drawn before the reader asks for all: a year
 * of them is a list to import, not to read. */
const shownAtFirst = 10;

export function CalendarFileView({
  csrf,
  datePrefs,
  search,
  navigate,
  addToast
}: {
  csrf: string;
  datePrefs?: DatePrefs;
  search: string;
  navigate: (url: string) => void;
  addToast: AddToast;
}) {
  // Read once: the parameter leaves the address bar as soon as the app has
  // handed the file over, and the file must not leave with it.
  const [shareID] = useState(() => new URLSearchParams(search).get("android_share") || "");
  const [file, setFile] = useState<File | null>(null);
  const [calendar, setCalendar] = useState<MessageCalendar | null>(null);
  const [loading, setLoading] = useState(Boolean(shareID));
  const [problem, setProblem] = useState("");
  const [added, setAdded] = useState<Record<number, AddedEvent>>({});
  const [showAll, setShowAll] = useState(false);
  const [importing, setImporting] = useState(false);
  const chooser = useRef<HTMLInputElement>(null);
  /** reading numbers the attempts, so an answer for a file the reader has
   * already replaced is dropped. */
  const reading = useRef(0);
  /** The token at the time of the request. A new one must not start the effect
   * below again: the app gives a file away once. */
  const csrfRef = useRef(csrf);
  csrfRef.current = csrf;

  const read = useCallback(async (next: File) => {
    const attempt = ++reading.current;
    setFile(next);
    setCalendar(null);
    setProblem("");
    setAdded({});
    setShowAll(false);
    setImporting(false);
    if (next.size > maxCalendarFileBytes) {
      setLoading(false);
      setProblem(tooLarge);
      return;
    }
    setLoading(true);
    try {
      const data = await api.readCalendarFile(csrfRef.current, next);
      if (attempt === reading.current) setCalendar(data);
    } catch (err) {
      if (attempt === reading.current) setProblem(messageFromError(err));
    } finally {
      if (attempt === reading.current) setLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!shareID) return;
    let cancelled = false;
    setLoading(true);
    const refuse = (reason: string) => {
      if (cancelled) return;
      setLoading(false);
      setProblem(reason);
    };
    const gone = "The file is no longer available. Open it again, or choose it here.";
    loadAndroidSharedFiles(shareID, maxCalendarFileBytes).then(
      (files) => {
        if (!files[0]) refuse(gone);
        else if (!cancelled) void read(files[0]);
      },
      (err: unknown) => refuse(err instanceof SharedFileTooLargeError ? tooLarge : gone)
    );
    return () => {
      cancelled = true;
    };
  }, [shareID, read]);

  /** offered are the events a calendar could take, added by now or not. A
   * series whose first date does not take place is not among them: that date is
   * all an import could enter, so the reader picks one in the dialog. */
  const offered = useMemo(
    () =>
      (calendar?.events || [])
        .map((event, index) => ({ event, index }))
        .filter(
          ({ event }) =>
            calendar && offersAdding(calendar, event) && !event.first_gone && !Number.isNaN(new Date(event.start_at).getTime())
        ),
    [calendar]
  );
  const importable = Boolean(calendar?.can_add) && offered.length > 1;
  const held = calendar ? calendar.events.filter((event) => takesPlace(calendar, event) && event.in_calendars.length > 0).length : 0;
  const withoutFirst = calendar ? calendar.events.filter((event) => offersAdding(calendar, event) && event.first_gone).length : 0;
  const noteAdded = useCallback((index: number, entry: AddedEvent) => setAdded((current) => ({ ...current, [index]: entry })), []);

  return (
    <>
      <div className="content-head">
        <div>
          <h1>Calendar file</h1>
        </div>
        <button className="secondary" type="button" onClick={() => navigate(organizerURL("calendar"))}>
          <Icon name="calendar" />
          Open calendar
        </button>
      </div>
      <section className="panel calendar-file">
        {importable ? null : <CalendarImportNotice csrf={csrf} datePrefs={datePrefs} addToast={addToast} />}
        {file ? <p className="calendar-file-name">{file.name}</p> : null}
        {loading ? <p className="muted">Reading the file…</p> : null}
        {problem ? <div className="error" role="alert">{problem}</div> : null}
        {!file && !loading && !problem ? <p className="muted">Choose an .ics file to see its events and add them to your calendar.</p> : null}
        {calendar ? (
          <>
            {importable ? (
              <CalendarImport
                key={`import-${reading.current}`}
                events={offered.filter(({ index }) => !added[index])}
                csrf={csrf}
                datePrefs={datePrefs}
                addToast={addToast}
                onAdded={noteAdded}
                onRunningChange={setImporting}
              />
            ) : null}
            {held > 0 && calendar.events.length > 1 ? (
              <p className="muted">
                {held === 1
                  ? "1 event is already in one of your calendars and is not added again."
                  : `${held} events are already in one of your calendars and are not added again.`}
              </p>
            ) : null}
            {importable && withoutFirst > 0 ? (
              <p className="muted">
                {withoutFirst === 1
                  ? "1 repeating event is not added with the others, because its first date was moved or cancelled. Add it from its own card."
                  : `${withoutFirst} repeating events are not added with the others, because their first dates were moved or cancelled. Add them from their own cards.`}
              </p>
            ) : null}
            <CalendarCard
              key={reading.current}
              calendar={calendar}
              csrf={csrf}
              datePrefs={datePrefs}
              navigate={navigate}
              addToast={addToast}
              limit={showAll ? undefined : shownAtFirst}
              onShowAll={() => setShowAll(true)}
              addedElsewhere={added}
              onAdded={noteAdded}
              addingDisabled={importing}
            />
            {calendar.events.length === 0 ? <p className="muted">This file holds no events.</p> : null}
            {calendar.more ? (
              <p className="muted">Only the first {calendar.events.length} events were read. The file holds more.</p>
            ) : null}
            {!calendar.can_add && calendar.events.some((event) => offersAdding(calendar, event)) ? (
              <p className="muted">There is no calendar to add this to. Connect one under Settings first.</p>
            ) : null}
          </>
        ) : null}
        {!loading && !importing ? (
          <div className="calendar-file-actions">
            {problem && file ? (
              <button className="secondary" type="button" onClick={() => void read(file)}>
                <Icon name="sync" />
                Try again
              </button>
            ) : null}
            <button className="secondary" type="button" onClick={() => chooser.current?.click()}>
              <Icon name="folder" />
              {file ? "Choose another file" : "Choose a file"}
            </button>
          </div>
        ) : null}
        <input
          ref={chooser}
          type="file"
          accept=".ics,text/calendar"
          hidden
          onChange={(event) => {
            const chosen = event.target.files?.[0];
            // Cleared so that choosing the same file again is a change too.
            event.target.value = "";
            if (chosen) void read(chosen);
          }}
        />
      </section>
    </>
  );
}
