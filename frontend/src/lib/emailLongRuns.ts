// File overview: Lets over-long unbroken text in a message body wrap. A signed
// confirmation link written out as visible text is hundreds of characters
// without a space, and a table is never narrower than its widest unbreakable
// piece: one such link stretches the whole mail to thousands of pixels, every
// paragraph becomes a single line, and the frame, which does not scroll, cuts
// all of them off.
//
// Two steps, because the text is known once and the width is not. wrapLongRuns
// finds the runs when the document has loaded; fitLongRuns lets them break, and
// only while the message is wider than its frame. A run that may break anywhere
// has no minimum width left, so granting it to a mail that fits would squeeze
// the address column of a table that was fine. The same permission on the whole
// body is one line of CSS and does that to every column, prices included.

/**
 * Shortest run that is marked. It is a floor for what could be too wide, not a
 * claim that it is: plenty of e-mail addresses are longer. Whether a marked run
 * may break is decided by fitLongRuns, from the width it is drawn at.
 */
export const longRunLength = 30;

// Element names of our own: a sender's rule for span must not match them. All
// pieces of one text stay in one element, or each would become an item of its
// own where the text sits directly in a flex container.
const textTag = "rolltop-text";
const runTag = "rolltop-run";
const longAltAttribute = "data-rolltop-long-alt";
const shortenedAttribute = "data-rolltop-shortened";
const breakAttribute = "data-rolltop-break-runs";
const styleAttribute = "data-rolltop-long-run-style";
const markedSelector = `${runTag},img[${longAltAttribute}]`;

const breakable = [runTag, `img[${longAltAttribute}]`]
  .map((selector) => `html[${breakAttribute}] ${selector}:not([${shortenedAttribute}])`)
  .join(",");
// !important, because a sender's rule may carry it. The white-space is for text
// in a nowrap cell; a run holds no space that could collapse.
const longRunCSS = `${breakable}{overflow-wrap:anywhere!important;white-space:normal!important}`
  + `html:not([${breakAttribute}]) ${runTag} wbr,${runTag}[${shortenedAttribute}] wbr{display:none}`;

// What the browser keeps on one line: everything but a space it may break at.
// \s counts the no-break spaces as spaces, so they are added back.
const runPattern = new RegExp(`[\\S\\u00a0\\u2007\\u202f\\ufeff]{${longRunLength},}`, "g");
// The filler that pads a hidden preheader is a run of characters nobody sees.
const visibleCharacter = /[^\s\p{C}\p{M}]/u;
const wordWithNoBreakSpaces = /[^\u00a0\u2007\u202f]*[\u00a0\u2007\u202f]+|[^\u00a0\u2007\u202f]+/g;

const htmlNamespace = "http://www.w3.org/1999/xhtml";
const blockedParents = new Set(["SCRIPT", "STYLE", "TEMPLATE", "TEXTAREA", "TITLE", "OPTION"]);
// Elements that do not end a line: a link continues through them.
const inlineTags = new Set([
  "A", "ABBR", "ACRONYM", "B", "BDI", "BDO", "BIG", "CITE", "CODE", "DATA", "DEL", "DFN", "EM", "FONT", "I", "INS",
  "KBD", "LABEL", "MARK", "NOBR", "Q", "S", "SAMP", "SMALL", "SPAN", "STRIKE", "STRONG", "SUB", "SUP", "TIME", "TT",
  "U", "VAR"
]);

type Range = [start: number, end: number];

function isLongRun(value: string): boolean {
  return visibleCharacter.test(value);
}

function lineContainer(node: Text): Element | null {
  let element = node.parentElement;
  while (element && inlineTags.has(element.tagName)) element = element.parentElement;
  return element;
}

/** textLines groups the text nodes that are laid out one directly after another. */
function textLines(doc: Document, body: HTMLElement): Text[][] {
  const lines: Text[][] = [];
  let line: Text[] = [];
  let container: Element | null = null;
  const endLine = () => {
    if (line.length > 0) lines.push(line);
    line = [];
  };
  const walker = doc.createTreeWalker(body, NodeFilter.SHOW_TEXT | NodeFilter.SHOW_ELEMENT);
  for (let node = walker.nextNode(); node; node = walker.nextNode()) {
    if (node.nodeType !== Node.TEXT_NODE) {
      if (!inlineTags.has((node as Element).tagName)) endLine();
      continue;
    }
    const parent = node.parentElement;
    // An HTML element inside SVG text is not drawn, so that text would vanish.
    if (!parent || parent.namespaceURI !== htmlNamespace || blockedParents.has(parent.tagName)) continue;
    const nextContainer = lineContainer(node as Text);
    if (nextContainer !== container) endLine();
    container = nextContainer;
    line.push(node as Text);
  }
  endLine();
  return lines;
}

/** runRanges maps the runs of one line back onto the text nodes they cover. */
function runRanges(line: Text[]): Map<Text, Range[]> {
  const ranges = new Map<Text, Range[]>();
  let index = 0;
  let offset = 0;
  for (const match of line.map((node) => node.data).join("").matchAll(runPattern)) {
    if (!isLongRun(match[0])) continue;
    const end = match.index + match[0].length;
    while (index < line.length) {
      const node = line[index];
      const from = Math.max(match.index - offset, 0);
      const to = Math.min(end - offset, node.data.length);
      if (from < to) {
        const known = ranges.get(node);
        if (known) known.push([from, to]);
        else ranges.set(node, [[from, to]]);
      }
      // The next run may start in the node this one ends in.
      if (offset + node.data.length > end) break;
      offset += node.data.length;
      index += 1;
    }
  }
  return ranges;
}

function runElement(doc: Document, value: string): HTMLElement {
  const run = doc.createElement(runTag);
  // Words joined by no-break spaces are better broken between than inside.
  (value.match(wordWithNoBreakSpaces) || []).forEach((part, index) => {
    if (index > 0) run.appendChild(doc.createElement("wbr"));
    run.appendChild(doc.createTextNode(part));
  });
  return run;
}

function markRuns(doc: Document, node: Text, ranges: Range[]): void {
  const value = node.data;
  const holder = doc.createElement(textTag);
  let lastIndex = 0;
  for (const [start, end] of ranges) {
    if (start > lastIndex) holder.appendChild(doc.createTextNode(value.slice(lastIndex, start)));
    holder.appendChild(runElement(doc, value.slice(start, end)));
    lastIndex = end;
  }
  if (lastIndex < value.length) holder.appendChild(doc.createTextNode(value.slice(lastIndex)));
  node.replaceWith(holder);
}

/**
 * wrapLongRuns marks the over-long runs of a loaded message document. It changes
 * no text, so copying a link still copies all of it, and nothing is drawn
 * differently until fitLongRuns finds the message too wide. Run it after search
 * highlighting, which finds a phrase only while its text is still one node.
 */
export function wrapLongRuns(doc: Document | null | undefined): void {
  const body = doc?.body;
  if (!doc || !body || doc.head.querySelector(`[${styleAttribute}]`)) return;
  for (const line of textLines(doc, body)) {
    for (const [node, ranges] of runRanges(line)) markRuns(doc, node, ranges);
  }
  // A picture that is blocked is drawn as its alternative text.
  for (const image of Array.from(body.querySelectorAll("img[alt]"))) {
    const runs = (image.getAttribute("alt") || "").match(runPattern) || [];
    if (runs.some(isLongRun)) image.setAttribute(longAltAttribute, "");
  }
  if (!body.querySelector(markedSelector)) return;
  const style = doc.createElement("style");
  style.setAttribute(styleAttribute, "");
  style.textContent = longRunCSS;
  doc.head.appendChild(style);
}

// A sender who cuts a long link short with an ellipsis relies on it not
// wrapping. Only a box that really cuts something off counts: a table cell with
// the same style grows with the link instead.
function isShortened(element: Element): boolean {
  const view = element.ownerDocument.defaultView;
  for (let box = element.parentElement; view && box; box = box.parentElement) {
    if (box.scrollWidth > box.clientWidth && view.getComputedStyle(box).textOverflow !== "clip") return true;
  }
  return false;
}

/**
 * fitLongRuns lets the marked runs break while the message is wider than its
 * frame, and takes that back when it is not. Call it whenever the width may have
 * changed, before the height is measured.
 */
export function fitLongRuns(doc: Document | null | undefined): void {
  const root = doc?.documentElement;
  const body = doc?.body;
  if (!root || !body) return;
  const marked = Array.from(body.querySelectorAll(markedSelector));
  if (marked.length === 0) return;
  // Measured as the sender laid it out, or the answer would depend on the last.
  root.removeAttribute(breakAttribute);
  const width = root.clientWidth;
  const tooWide = Math.max(root.scrollWidth, body.scrollWidth) > width;
  // A box that hides its overflow keeps a table that sticks out from being seen
  // in the width of the document. Right-to-left text sticks out on the left.
  const sticksOut = (run: Element) => {
    const { left, right } = run.getBoundingClientRect();
    return right > width || left < 0;
  };
  if (!tooWide && !marked.some(sticksOut)) return;
  const shortened = marked.map(isShortened);
  marked.forEach((run, index) => run.toggleAttribute(shortenedAttribute, shortened[index]));
  root.setAttribute(breakAttribute, "");
}
