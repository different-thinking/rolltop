import { useEffect, useRef } from "react";
import { api } from "../../api";
import type { AddToast } from "../../appTypes";
import { messageFromError } from "../../lib/errors";
import { flushMailOutbox, useMailOutbox } from "../../lib/mailOutbox";
import { useServerReachable } from "../../lib/offline";
import { mailFailure } from "./sendFailure";

// A server that restarts or rate-limits leaves the browser online, and then no
// event says when to ask again.
const retryIntervalMS = 60_000;

/**
 * useMailOutboxFlush sends the mail waiting in the outbox as soon as the server
 * can be reached. It lives in App, so it goes whatever view is open.
 */
export function useMailOutboxFlush(userID: number, csrf: string, addToast: AddToast): void {
  const reachable = useServerReachable();
  const waiting = useMailOutbox(userID).filter((mail) => mail.state === "waiting").length;
  const addToastRef = useRef(addToast);
  addToastRef.current = addToast;
  // One flush, one report: every message it sends runs the effect below again.
  const reportedRef = useRef<Promise<unknown> | null>(null);
  useEffect(() => {
    if (!userID || !csrf || waiting === 0) return;
    const flush = () => {
      if (navigator.onLine === false) return;
      const running = flushMailOutbox(
        userID,
        (mail) => api.send(csrf, mail.form, mail.attachments, { requestID: mail.requestID }),
        mailFailure,
        messageFromError
      );
      if (reportedRef.current === running) return;
      reportedRef.current = running;
      void running.then(({ sent, warnings, refused, unconfirmed }) => {
        const say = addToastRef.current;
        if (sent > 0) say(sent === 1 ? "The message in your outbox has been sent." : `${sent} messages in your outbox have been sent.`, "success");
        warnings.forEach((warning) => say(`Message sent, but it could not be filed on the server: ${warning}`, "error"));
        if (refused > 0) {
          say(refused === 1 ? "A message in your outbox was not sent. Open the outbox to see why." : `${refused} messages in your outbox were not sent. Open the outbox to see why.`, "error");
        }
        if (unconfirmed > 0) say("A message in your outbox may or may not have been sent. Open the outbox to decide.", "error");
      });
    };
    const flushWhenShown = () => {
      if (document.visibilityState === "visible") flush();
    };
    if (reachable) flush();
    const timer = window.setInterval(flush, retryIntervalMS);
    document.addEventListener("visibilitychange", flushWhenShown);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", flushWhenShown);
    };
  }, [userID, csrf, reachable, waiting]);
}
