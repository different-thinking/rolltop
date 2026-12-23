// File overview: The one gate HTML passes before it is written into the app's
// own document.

import DOMPurify from "dompurify";

// An editor is part of the page rather than a sandboxed frame, so what is put
// into one is treated as untrusted wherever it came from: a quoted message, a
// draft another client wrote, a stored signature, a copy recovered from this
// browser. The server sanitizes quoted mail as well; this is the pass that
// reads it with the same parser that is about to render it.
export function editorSafeHTML(html: string): string {
  return DOMPurify.sanitize(html, {
    USE_PROFILES: { html: true },
    FORBID_TAGS: ["script", "style", "iframe", "object", "embed", "form", "meta", "base", "link"],
    FORBID_ATTR: ["contenteditable"]
  });
}
