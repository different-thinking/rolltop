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

/** parkQuotedRemoteContent takes the references a browser would fetch out of the
 * quoted and forwarded blocks. Call it before the markup enters the page. */
export function parkQuotedRemoteContent(root: ParentNode): void {
  for (const block of Array.from(root.querySelectorAll(quotedSourceSelector))) {
    for (const element of [block, ...Array.from(block.querySelectorAll("*"))]) {
      for (const name of fetchingAttributes) {
        const value = element.getAttribute(name);
        // Every candidate of a srcset is an address of its own, so its first one
        // being local says nothing about the rest.
        if (value === null || (name !== "srcset" && localReference.test(value))) continue;
        park(element, name, value);
      }
      const style = element.getAttribute("style");
      if (style !== null && fetchingStyle.test(style)) park(element, "style", style);
    }
  }
}

function park(element: Element, name: string, value: string): void {
  element.setAttribute(parkedPrefix + name, value);
  element.removeAttribute(name);
}

/** restoreQuotedRemoteContent undoes it for the message that leaves. */
export function restoreQuotedRemoteContent(root: ParentNode): void {
  for (const name of [...fetchingAttributes, "style"]) {
    for (const element of Array.from(root.querySelectorAll(`[${parkedPrefix}${name}]`))) {
      const value = element.getAttribute(parkedPrefix + name) || "";
      element.removeAttribute(parkedPrefix + name);
      // What the writer put there since is newer than what was parked.
      if (!element.hasAttribute(name)) element.setAttribute(name, value);
    }
  }
}

/** hasParkedImages says whether the editor holds pictures it does not show. */
export function hasParkedImages(root: ParentNode): boolean {
  return root.querySelector(`img[${parkedPrefix}src]`) !== null;
}
