// File overview: Signing this browser out on the server.

import { api, ApiError } from "../api";

/** endSession ends this browser's session on the server. A refused token says that
 * the session this page belongs to is gone, but another tab may have signed in
 * again since; then that session is the one to end. */
export async function endSession(csrf: string): Promise<void> {
  try {
    await api.logout(csrf);
  } catch (err) {
    if (!(err instanceof ApiError && err.status === 403)) throw err;
    const current = await api.bootstrap();
    if (current.user) await api.logout(current.csrf);
  }
}
