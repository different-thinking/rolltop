/**
 * File overview: Watching the reader's import of a calendar file. The server
 * runs it (backend/web/calendar_import.go); a page only asks how far it is, so
 * it may be left, suspended or reloaded at any time and finds the import again.
 */

import { useCallback, useEffect, useRef, useState } from "react";
import { api } from "../../api";
import type { CalendarImportInput, CalendarImportStatus } from "../../types";

/** askEvery is how often a running import is asked for. */
const askEvery = 1000;

type Answer = { import: CalendarImportStatus | null };

export type CalendarImportWatch = {
  status: CalendarImportStatus | null;
  /** lost is the import that was running when last seen and that the server no
   * longer knows, because it was restarted meanwhile. */
  lost: CalendarImportStatus | null;
  start: (csrf: string, input: CalendarImportInput) => Promise<void>;
  stop: (csrf: string, id: string) => Promise<void>;
  dismiss: (csrf: string, id: string) => Promise<void>;
};

export function useCalendarImport(): CalendarImportWatch {
  const [seen, setSeen] = useState<{ status: CalendarImportStatus | null; lost: CalendarImportStatus | null }>({
    status: null,
    lost: null
  });
  /** Numbers the requests: an answer older than the last one taken is dropped. */
  const asked = useRef(0);
  const taken = useRef(0);

  const take = useCallback((next: CalendarImportStatus | null) => {
    setSeen((current) => {
      const before = current.status;
      // Read elsewhere, so news only where it was last seen running.
      if (next?.dismissed && !(before?.running && before.id === next.id)) return { status: null, lost: current.lost };
      if (before?.running && next?.id !== before.id) return { status: next, lost: before };
      return { status: next, lost: next?.running ? null : current.lost };
    });
  }, []);

  const ask = useCallback(async () => {
    const number = ++asked.current;
    try {
      const answer = await api.calendarImport();
      if (number <= taken.current) return;
      taken.current = number;
      take(answer.import);
    } catch {
      // Not reached: what was last seen stands, and the next question follows.
    }
  }, [take]);

  /** What the reader asked for is newer than every question still out. */
  const act = useCallback(
    async (request: Promise<Answer>) => {
      const answer = await request;
      taken.current = asked.current;
      take(answer.import);
    },
    [take]
  );

  useEffect(() => {
    void ask();
    const onVisible = () => {
      if (document.visibilityState === "visible") void ask();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => document.removeEventListener("visibilitychange", onVisible);
  }, [ask]);

  const running = Boolean(seen.status?.running);
  useEffect(() => {
    if (!running) return;
    let timer = 0;
    let over = false;
    const next = () => {
      timer = window.setTimeout(async () => {
        if (document.visibilityState === "visible") await ask();
        if (!over) next();
      }, askEvery);
    };
    next();
    return () => {
      over = true;
      window.clearTimeout(timer);
    };
  }, [ask, running]);

  const start = useCallback(
    (csrf: string, input: CalendarImportInput) =>
      // The page that started it has not shown how it ended, whoever else has.
      act(
        api.startCalendarImport(csrf, input).then((answer) => ({
          import: answer.import && { ...answer.import, dismissed: false }
        }))
      ),
    [act]
  );
  const stop = useCallback((csrf: string, id: string) => act(api.stopCalendarImport(csrf, id)), [act]);
  const dismiss = useCallback(
    async (csrf: string, id: string) => {
      // Gone from the page at once: nothing is left to do with it.
      setSeen((current) => ({
        status: current.status?.id === id ? null : current.status,
        lost: current.lost?.id === id ? null : current.lost
      }));
      await act(api.dismissCalendarImport(csrf, id));
    },
    [act]
  );
  return { ...seen, start, stop, dismiss };
}
