// File overview: One notice for filings that failed together. Every swiped or
// deleted message is a mutation of its own, so a reason they all share - no
// connection, a mail server that refuses the login - used to be said once per
// message, in a stack of identical red bars that covered the list on a phone.

import type { AddToast } from "../appTypes";

// Long enough for requests that fail for one reason to report in, short enough
// that a lone failure still reads as an answer.
const gatherMS = 400;

type FailureGroup = { ids: Set<number>; showAgain: (() => void)[]; addToast: AddToast };

const groups = new Map<string, FailureGroup>();

/**
 * reportFilingFailure says why filed mail did not move, and keeps it filed: the
 * toast carries the way back onto the screen. Failures giving the same reason
 * within a moment of each other share one toast, whose button brings all of
 * them back.
 */
export function reportFilingFailure(addToast: AddToast, reason: string, ids: number[], showAgain: () => void): void {
  // Some reasons are sentences already and arrive with a second full stop.
  const message = reason.replace(/\.{2}$/, ".");
  if (ids.length === 0) {
    addToast(message, "error");
    return;
  }
  let group = groups.get(message);
  if (!group) {
    group = { ids: new Set(), showAgain: [], addToast };
    groups.set(message, group);
    setTimeout(() => {
      const gathered = groups.get(message);
      groups.delete(message);
      if (!gathered) return;
      const count = gathered.ids.size;
      const hidden = count === 1
        ? "It stays hidden here until you show it again."
        : `${count.toLocaleString()} messages stay hidden here until you show them again.`;
      gathered.addToast(`${message} ${hidden}`, "error", {
        label: "Show again",
        onUndo: () => gathered.showAgain.forEach((show) => show()),
        onCommit: () => undefined
      });
    }, gatherMS);
  }
  ids.forEach((id) => group.ids.add(id));
  group.showAgain.push(showAgain);
}
