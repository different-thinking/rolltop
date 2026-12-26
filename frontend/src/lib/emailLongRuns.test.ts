// File overview: Pins which text of a message body is marked as an over-long
// run and when the marked runs may break: only while the message is wider than
// its frame, so a mail that fits is drawn the way its sender laid it out.

import { describe, expect, it } from "vitest";
import { fitLongRuns, longRunLength, wrapLongRuns } from "./emailLongRuns";
import { highlightEmailDocument } from "./searchHighlight";

const link = `https://mail.example/confirm?token=${"aB3xK9".repeat(50)}`;

function messageDocument(body: string): Document {
  const doc = new DOMParser().parseFromString(`<!doctype html><html><head></head><body>${body}</body></html>`, "text/html");
  // happy-dom gives a parsed document no images collection; browsers do.
  Object.defineProperty(doc, "images", { value: [] });
  return doc;
}

function runs(doc: Document): Element[] {
  return Array.from(doc.querySelectorAll("rolltop-run"));
}

function runTexts(doc: Document): string[] {
  return runs(doc).map((run) => run.textContent || "");
}

// happy-dom lays nothing out, so the widths a browser would report are set.
function setWidths(doc: Document, frame: number, content: number) {
  Object.defineProperty(doc.documentElement, "clientWidth", { value: frame, configurable: true });
  Object.defineProperty(doc.documentElement, "scrollWidth", { value: frame, configurable: true });
  Object.defineProperty(doc.body, "scrollWidth", { value: content, configurable: true });
}

function mayBreak(doc: Document): boolean {
  return doc.documentElement.hasAttribute("data-rolltop-break-runs");
}

describe("wrapLongRuns", () => {
  it("marks only the long link and keeps the text around it", () => {
    const doc = messageDocument(`<table><tr><td><p>Klicke hier: ${link} Danke</p></td></tr></table>`);
    wrapLongRuns(doc);
    expect(runTexts(doc)).toEqual([link]);
    expect(doc.querySelector("p")?.textContent).toBe(`Klicke hier: ${link} Danke`);
  });

  it("keeps the pieces of one text in one element", () => {
    const doc = messageDocument(`<div style="display:flex">Klicke hier: ${link} Danke</div>`);
    wrapLongRuns(doc);
    expect(doc.querySelector("div")?.childNodes).toHaveLength(1);
  });

  it("keeps a link a link", () => {
    const doc = messageDocument(`<a href="${link}">${link}</a>`);
    wrapLongRuns(doc);
    expect(doc.querySelector("a")?.getAttribute("href")).toBe(link);
    expect(doc.querySelector("a")?.textContent).toBe(link);
  });

  it("handles several runs in one text", () => {
    const doc = messageDocument(`<p>${link} und ${link}</p>`);
    wrapLongRuns(doc);
    expect(runTexts(doc)).toEqual([link, link]);
    expect(doc.querySelector("p")?.textContent).toBe(`${link} und ${link}`);
  });

  it("leaves ordinary mail untouched", () => {
    const body = `<table><tbody><tr><th>Einzelpreis</th><td>14.988,00&nbsp;€</td><td>${"x".repeat(longRunLength - 1)}</td></tr></tbody></table>`;
    const doc = messageDocument(body);
    const before = doc.documentElement.outerHTML;
    wrapLongRuns(doc);
    expect(doc.documentElement.outerHTML).toBe(before);
  });

  it("follows a run through inline elements", () => {
    const doc = messageDocument(`<p>Hier: <a>https://mail.example/<b>confirm?token=</b>aB3xK9aB3xK9</a> Danke</p>`);
    wrapLongRuns(doc);
    expect(runTexts(doc)).toEqual(["https://mail.example/", "confirm?token=", "aB3xK9aB3xK9"]);
    expect(doc.querySelector("b")?.textContent).toBe("confirm?token=");
  });

  it("does not join text across a line end or a block", () => {
    const word = "x".repeat(longRunLength - 5);
    const doc = messageDocument(`<div>${word}<br>${word}<p>${word}</p>${word}</div><table><tr><td>${word}</td><td>${word}</td></tr></table>`);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(0);
  });

  it("offers a break between words joined by no-break spaces", () => {
    const text = "Monatliche\u00a0Betreuung\u00a0aller\u00a0Arbeitsplätze";
    const doc = messageDocument(`<p>${text}</p>`);
    wrapLongRuns(doc);
    expect(runTexts(doc)).toEqual([text]);
    expect(runs(doc)[0].querySelectorAll("wbr")).toHaveLength(3);
  });

  it("ignores the invisible filler of a preheader", () => {
    const doc = messageDocument(`<div>${"\u034f\u200c\u00a0\u2007\ufeff".repeat(40)}</div>`);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(0);
  });

  it("leaves style sheets and SVG text alone", () => {
    const doc = messageDocument(`<style>.${"a".repeat(60)}{color:red}</style><svg><text>${link}</text></svg>`);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(0);
  });

  it("marks noscript text, which a frame without scripts shows", () => {
    const doc = messageDocument(`<p>Hallo</p>`);
    const noscript = doc.createElement("noscript");
    noscript.appendChild(doc.createTextNode(link));
    doc.body.appendChild(noscript);
    wrapLongRuns(doc);
    expect(runTexts(doc)).toEqual([link]);
  });

  it("marks a picture whose alternative text is too long", () => {
    const doc = messageDocument(`<img alt="${link}"><img alt="Logo der Firma">`);
    wrapLongRuns(doc);
    expect(doc.querySelectorAll("img[data-rolltop-long-alt]")).toHaveLength(1);
  });

  it("does not mark a run twice", () => {
    const doc = messageDocument(`<p>${link}</p>`);
    wrapLongRuns(doc);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(1);
  });

  it("keeps a search phrase that reaches into the run", () => {
    const number = "00340434161094021500000000000012";
    const doc = messageDocument(`<p>Ihre Sendung ${number} kommt</p>`);
    highlightEmailDocument(doc, `"Sendung ${number}"`);
    wrapLongRuns(doc);
    expect(doc.querySelector("mark")?.textContent).toBe(`Sendung ${number}`);
    expect(runTexts(doc)).toEqual([number]);
  });

  it("accepts a missing document", () => {
    expect(() => wrapLongRuns(null)).not.toThrow();
    expect(() => fitLongRuns(null)).not.toThrow();
  });
});

describe("fitLongRuns", () => {
  it("lets runs break only while the message is wider than its frame", () => {
    const doc = messageDocument(`<p>${link}</p>`);
    wrapLongRuns(doc);
    setWidths(doc, 362, 362);
    fitLongRuns(doc);
    expect(mayBreak(doc)).toBe(false);
    setWidths(doc, 362, 2640);
    fitLongRuns(doc);
    expect(mayBreak(doc)).toBe(true);
    setWidths(doc, 3000, 3000);
    fitLongRuns(doc);
    expect(mayBreak(doc)).toBe(false);
  });

  it.each([
    ["right", { left: 18, right: 2600 }],
    ["left, as right-to-left text does", { left: -2256, right: 341 }]
  ])("sees a run that sticks out of a box hiding its overflow to the %s", (_side, rect) => {
    const doc = messageDocument(`<div style="overflow:hidden">${link}</div>`);
    wrapLongRuns(doc);
    setWidths(doc, 362, 362);
    runs(doc)[0].getBoundingClientRect = () => rect as DOMRect;
    fitLongRuns(doc);
    expect(mayBreak(doc)).toBe(true);
  });

  it("does nothing for a wide message without an over-long run", () => {
    const doc = messageDocument(`<p>Hallo</p>`);
    wrapLongRuns(doc);
    setWidths(doc, 362, 600);
    fitLongRuns(doc);
    expect(mayBreak(doc)).toBe(false);
  });
});

describe("highlightEmailDocument", () => {
  it("leaves SVG text alone, where a mark is not drawn", () => {
    const doc = messageDocument(`<p>token</p><svg><text>token</text></svg>`);
    highlightEmailDocument(doc, "token");
    expect(doc.querySelectorAll("mark")).toHaveLength(1);
    expect(doc.querySelector("svg mark")).toBeNull();
  });
});
