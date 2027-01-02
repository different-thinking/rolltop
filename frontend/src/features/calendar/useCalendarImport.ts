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
   * longer answers with: it was restarted meanwhile, or another import followed. */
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
      if (before?.running && next?.id !== before.id) return { status: next?.dismissed ? null : next, lost: before };
      // Read elsewhere, so news only where it was last seen running.
      if (next?.dismissed && !before?.running) return { status: null, lost: current.lost };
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
  const settle = useCallback(
    (answer: Answer) => {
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
    async (csrf: string, input: CalendarImportInput) => {
      let answer: Answer;
      try {
        answer = await api.startCalendarImport(csrf, input);
      } catch (err) {
        // The start may have arrived although its answer did not. And if another
        // import is in the way, it has to be on the page to be stopped.
        const known = await api.calendarImport().catch(() => null);
        if (!known?.import || known.import.id !== input.id) {
          if (known) settle(known);
          throw err;
        }
        answer = known;
      }
      // The page that started it has not shown how it ended, whoever else has.
      settle({ import: answer.import && { ...answer.import, dismissed: false } });
    },
    [settle]
  );
  const stop = useCallback(
    async (csrf: string, id: string) => settle(await api.stopCalendarImport(csrf, id)),
    [settle]
  );
  const dismiss = useCallback(
    async (csrf: string, id: string) => {
      // Gone from the page at once: nothing is left to do with it.
      setSeen((current) => ({
        status: current.status?.id === id ? null : current.status,
        lost: current.lost?.id === id ? null : current.lost
      }));
      settle(await api.dismissCalendarImport(csrf, id));
    },
    [settle]
  );
  return { ...seen, start, stop, dismiss };
}
