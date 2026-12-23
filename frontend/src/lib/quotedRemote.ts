// File overview: Keeps the message being answered from loading anything while
// it stands in the editor.
//
// The editor is part of the app's page, so a picture in quoted mail would be
// fetched by the reader's own browser the moment they press Reply: the sender
// learns that the message was read, when, and from which address, even though
// the message view had blocked the same picture. The reference is parked in a
// data attribute instead and put back on the way out, so the mail that is sent
// or saved as a draft still carries it.

import { quotedSourceSelector } from "./html";

const parkedPrefix = "data-rolltop-parked-";
const fetchingAttributes = ["src", "srcset", "poster", "background"];
const localReference = /^\s*(?:data|cid|blob):/i;
// A backslash is an escape, which can spell url( without the letters.
const fetchingStyle = /\\|url|image|src\s*\(/i;

// A draft may have been started in another mail client, which marks what it
// quotes in its own way.
const quoteSelector = `${quotedSourceSelector}, blockquote, .gmail_quote, .yahoo_quoted, .moz-forward-container`;
// Outlook puts a marker in front of the quoted message instead of a block
// around it: everything behind it is quoted.
const quoteStartSelector = "#divRplyFwdMsg, #appendonsend";

/** parkQuotedRemoteContent takes the references a browser would fetch out of
 * quoted and forwarded mail. Call it before the markup enters the page. */
export function parkQuotedRemoteContent(root: ParentNode): void {
  // Document order: a parent is always decided before what it contains, so every
  // element is looked at once however deeply the quotes are nested.
  const quoted = new Set<Node | null>();
  for (const element of Array.from(root.querySelectorAll("*"))) {
    if (element.matches(quoteStartSelector)) quoted.add(element.parentNode);
    if (!quoted.has(element.parentNode) && !element.matches(quoteSelector)) continue;
    quoted.add(element);
    for (const name of fetchingAttributes) {
      const value = element.getAttribute(name);
      // Every candidate of a srcset is an address of its own, so its first one
      // being local says nothing about the rest.
      if (value === null || (name !== "srcset" && localReference.test(value))) continue;
      element.setAttribute(parkedPrefix + name, value);
      element.removeAttribute(name);
    }
    const style = element.getAttribute("style");
    if (style !== null && fetchingStyle.test(style)) {
      element.setAttribute(`${parkedPrefix}style`, joinStyles(element.getAttribute(`${parkedPrefix}style`), style));
      element.removeAttribute("style");
    }
  }
}

/** restoreQuotedRemoteContent undoes it for the message that leaves. */
export function restoreQuotedRemoteContent(root: ParentNode): void {
  for (const name of [...fetchingAttributes, "style"]) {
    for (const element of Array.from(root.querySelectorAll(`[${parkedPrefix}${name}]`))) {
      const parked = element.getAttribute(parkedPrefix + name) || "";
      const current = element.getAttribute(name);
      element.removeAttribute(parkedPrefix + name);
      if (name === "style") element.setAttribute(name, joinStyles(parked, current));
      // What the writer put there since is newer than what was parked.
      else if (current === null) element.setAttribute(name, parked);
    }
  }
}

// The browser writes a style of its own onto an element while its text is
// edited. The later declaration wins, so the newer one goes last.
function joinStyles(older: string | null, newer: string | null): string {
  if (!older || !newer) return older || newer || "";
  return `${older.replace(/[;\s]+$/, "")}; ${newer}`;
}

/** hasParkedImages says whether the editor holds pictures it does not show. */
export function hasParkedImages(root: ParentNode): boolean {
  return root.querySelector(`img[${parkedPrefix}src], img[${parkedPrefix}srcset]`) !== null;
}
