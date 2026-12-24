// File overview: Names for the reader's decisions. The server answers a request
// it has seen the name of with what the first one got (answerOnce and
// compose_submission.go in backend/web).

/** newRequestID names one decision. Not crypto.randomUUID: a browser offers that
 * on HTTPS only, and Rolltop also runs on plain-http home networks. */
export function newRequestID(): string {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, "0")).join("");
}
