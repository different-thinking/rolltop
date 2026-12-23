// File overview: The one gate HTML passes before it is written into the app's
// own document.

import DOMPurify from "dompurify";

const editorConfig = {
  USE_PROFILES: { html: true },
  FORBID_TAGS: ["script", "style", "iframe", "object", "embed", "form", "meta", "base", "link"],
  FORBID_ATTR: ["contenteditable"]
};

// An editor is part of the page rather than a sandboxed frame, so what is put
// into one is treated as untrusted wherever it came from: a quoted message, a
// draft another client wrote, a stored signature, a copy recovered from this
// browser. The server sanitizes quoted mail as well; this is the pass that
// reads it with the same parser that is about to render it.
export function editorSafeHTML(html: string): string {
  return DOMPurify.sanitize(html, editorConfig);
}

/** editorSafeContent is the same gate for a caller that goes on changing the
 * markup. It hands over the sanitized tree, so that the text is not parsed once
 * more in between: another round can turn clean markup into something the
 * sanitizer did not see. The tree lives in a template, where nothing loads. */
export function editorSafeContent(html: string): HTMLTemplateElement {
  const template = document.createElement("template");
  const content = DOMPurify.sanitize(html, { ...editorConfig, RETURN_DOM_FRAGMENT: true });
  if (content) template.content.append(content);
  return template;
}
