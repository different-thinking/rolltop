// File overview: One notice for actions that failed together. Every swiped or
// deleted message is a mutation of its own, so a reason they all share - no
// connection, a mail server that refuses the login - used to be said once per
// message, in a stack of identical red bars that covered the list on a phone.

import type { AddToast } from "../appTypes";
import { whenPageVisible } from "./deliver";

// Long enough for requests that fail for one reason to report in, short enough
// that a lone failure still reads as an answer.
const gatherMS = 400;

type FailureGroup = { ids: Set<number>; showAgain: (() => void)[]; afterShow?: () => void; addToast: AddToast };

const groups = new Map<string, FailureGroup>();

/**
 * reportFailure says why an action failed. Failures giving the same reason within
 * a moment of each other share one toast, and the toast waits for the reader: one
 * raised while the app is in the background would be gone before they saw it.
 */
export function reportFailure(addToast: AddToast, reason: string): void {
  gather(addToast, reason, []);
}

/**
 * reportFilingFailure says why filed mail did not move, and keeps it filed: the
 * toast carries the way back onto the screen, and one that several failures share
 * brings all of them back. `afterShow` is what a list does once its rows are back,
 * and runs once however many failures share the toast.
 */
export function reportFilingFailure(addToast: AddToast, reason: string, ids: number[], showAgain: () => void, afterShow?: () => void): void {
  gather(addToast, reason, ids, showAgain, afterShow);
}

function gather(addToast: AddToast, reason: string, ids: number[], showAgain?: () => void, afterShow?: () => void) {
  // Some reasons are sentences already and arrive with a second full stop.
  const message = reason.replace(/\.{2}$/, ".");
  const key = `${ids.length > 0 ? "hidden" : "shown"}:${message}`;
  let group = groups.get(key);
  if (!group) {
    group = { ids: new Set(), showAgain: [], addToast };
    groups.set(key, group);
    setTimeout(() => void whenPageVisible().then(() => {
      const gathered = groups.get(key);
      groups.delete(key);
      if (gathered) raise(message, gathered);
    }), gatherMS);
  }
  ids.forEach((id) => group.ids.add(id));
  if (showAgain) group.showAgain.push(showAgain);
  if (afterShow) group.afterShow = afterShow;
}

function raise(message: string, { ids, showAgain, afterShow, addToast }: FailureGroup) {
  if (ids.size === 0) {
    addToast(message, "error");
    return;
  }
  const hidden = ids.size === 1
    ? "It stays hidden here until you show it again."
    : `${ids.size.toLocaleString()} messages stay hidden here until you show them again.`;
  addToast(`${message} ${hidden}`, "error", {
    label: "Show again",
    notice: true,
    onUndo: () => {
      showAgain.forEach((show) => show());
      afterShow?.();
    },
    onCommit: () => undefined
  });
}
