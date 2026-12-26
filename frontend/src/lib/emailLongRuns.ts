// File overview: Lets over-long unbroken text in a message body wrap. A signed
// confirmation link written out as visible text is hundreds of characters
// without a space, and a table is never narrower than its widest unbreakable
// piece: one such link stretches the whole mail to thousands of pixels, every
// paragraph becomes a single line, and the frame, which does not scroll, cuts
// all of them off.
//
// Only the run itself may break anywhere. The same permission on the whole body
// is one line of CSS and the wrong one: it takes the minimum width away from
// every table column, so an invoice that fits today gets its prices and
// headings broken in the middle of a word.

/**
 * Shortest run that may break anywhere. Ordinary words and most addresses stay
 * below it, and a run that does fits a phone at the size mail is written in.
 */
export const longRunLength = 30;

const markerAttribute = "data-rolltop-long-run";
const blockedParents = new Set(["SCRIPT", "STYLE", "NOSCRIPT", "TEMPLATE", "TEXTAREA", "TITLE", "OPTION"]);
const htmlNamespace = "http://www.w3.org/1999/xhtml";

/**
 * wrapLongRuns marks every over-long run in a loaded message document as
 * breakable. It changes no text, so copying a link still copies all of it. Run
 * it before search highlighting, which splits the text a run is found in.
 */
export function wrapLongRuns(doc: Document | null | undefined): void {
  const body = doc?.body;
  if (!doc || !body) return;
  const pattern = new RegExp(`\\S{${longRunLength},}`, "g");
  const walker = doc.createTreeWalker(body, NodeFilter.SHOW_TEXT);
  const nodes: Text[] = [];
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    const parent = node.parentElement;
    // An HTML element inside SVG text is not drawn, so that text would vanish.
    if (!parent || parent.namespaceURI !== htmlNamespace) continue;
    if (blockedParents.has(parent.tagName) || parent.hasAttribute(markerAttribute)) continue;
    if ((node.nodeValue || "").search(pattern) >= 0) nodes.push(node as Text);
  }
  for (const node of nodes) {
    const value = node.nodeValue || "";
    const fragment = doc.createDocumentFragment();
    let lastIndex = 0;
    for (const match of value.matchAll(pattern)) {
      if (match.index > lastIndex) fragment.appendChild(doc.createTextNode(value.slice(lastIndex, match.index)));
      const run = doc.createElement("span");
      run.setAttribute(markerAttribute, "");
      run.style.setProperty("overflow-wrap", "anywhere");
      run.textContent = match[0];
      fragment.appendChild(run);
      lastIndex = match.index + match[0].length;
    }
    if (lastIndex < value.length) fragment.appendChild(doc.createTextNode(value.slice(lastIndex)));
    node.parentNode?.replaceChild(fragment, node);
  }
}
