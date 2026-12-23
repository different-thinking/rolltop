// File overview: How a link inside a previewed document may open.

/** documentLinkTarget is the address a link in somebody else's document may
 * open: a web page or a mail address. A link without a scheme would open a page
 * of the app, and any other scheme is not one a document may start. */
export function documentLinkTarget(value: unknown): string {
  const address = String(value ?? "").trim();
  return /^(?:https?:\/\/|mailto:)/i.test(address) ? address : "";
}

/** guardDocumentLinks holds every new window to that rule until the returned
 * function is called, and never lets it reach back to this page.
 *
 * The PDF viewer opens the entries of a document's outline with a bare
 * window.open, which hands the opened site a reference it can use to send the
 * app's own tab somewhere else. The library offers no setting for it. */
export function guardDocumentLinks(win: Window): () => void {
  const original = win.open;
  const guarded: typeof win.open = (url) => {
    const target = documentLinkTarget(url);
    if (target) original.call(win, target, "_blank", "noopener,noreferrer");
    return null;
  };
  win.open = guarded;
  return () => {
    if (win.open === guarded) win.open = original;
  };
}
