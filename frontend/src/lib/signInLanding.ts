// File overview: The page to go to once the reader has signed in. Signing in
// ends on the mail list, except for what the Android app handed over: a
// calendar file to open or files to send. The app holds those for a few minutes
// under an id that only the address names, so dropping the address on the way to
// the sign-in page dropped the file with it.
//
// Kept in sessionStorage and not in memory, because signing in through a
// provider leaves the page and comes back.

import type { LocationState } from "../appTypes";

const storageKey = "rolltop:sign-in-landing";

/** The app forgets a shared file after this long (NativeShareStore.kt). */
const landingTTLMS = 15 * 60_000;

/** keepSignInLanding remembers an address that carries a shared file. */
export function keepSignInLanding(location: LocationState, now = Date.now()) {
  if (!new URLSearchParams(location.search).get("android_share")) return;
  try {
    window.sessionStorage.setItem(storageKey, JSON.stringify({ url: location.path + location.search, at: now }));
  } catch {
    // Without storage the reader lands on their mail, as after any sign-in.
  }
}

/** takeSignInLanding hands the remembered address out once, or "". */
export function takeSignInLanding(now = Date.now()): string {
  try {
    const stored = window.sessionStorage.getItem(storageKey);
    if (!stored) return "";
    window.sessionStorage.removeItem(storageKey);
    const { url, at } = JSON.parse(stored) as { url?: unknown; at?: unknown };
    if (typeof url !== "string" || typeof at !== "number" || now - at > landingTTLMS) return "";
    // An address of this app, never one that leads elsewhere.
    return /^\/(?![/\\])/.test(url) ? url : "";
  } catch {
    return "";
  }
}
