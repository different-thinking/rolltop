// File overview: Where this device gets its notifications.

import { androidNativeAvailable, androidPushSubscription } from "./androidNative";

/**
 * currentPushEndpoint names the push endpoint of this device, or "" when it has
 * none. Signing the other devices out ends theirs and keeps this one. An
 * endpoint that cannot be read is no reason to keep the others signed in: this
 * device then registers again the next time the app starts.
 */
export async function currentPushEndpoint(): Promise<string> {
  try {
    if (androidNativeAvailable()) return (await androidPushSubscription())?.endpoint || "";
    const registration = await navigator.serviceWorker?.getRegistration("/");
    return (await registration?.pushManager?.getSubscription())?.endpoint || "";
  } catch {
    return "";
  }
}
