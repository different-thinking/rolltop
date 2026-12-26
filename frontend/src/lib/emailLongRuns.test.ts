// File overview: Pins which text of a message body may break anywhere: the
// over-long run that would stretch the mail, and nothing around it.

import { describe, expect, it } from "vitest";
import { longRunLength, wrapLongRuns } from "./emailLongRuns";
import { highlightEmailDocument } from "./searchHighlight";

const link = `https://mail.example/confirm?token=${"aB3xK9".repeat(50)}`;

function messageDocument(body: string): Document {
  return new DOMParser().parseFromString(`<!doctype html><html><head></head><body>${body}</body></html>`, "text/html");
}

function runs(doc: Document): HTMLElement[] {
  return Array.from(doc.querySelectorAll<HTMLElement>("[data-rolltop-long-run]"));
}

describe("wrapLongRuns", () => {
  it("lets only the long link break and keeps the text around it", () => {
    const doc = messageDocument(`<table><tr><td><p>Klicke hier: ${link} Danke</p></td></tr></table>`);
    wrapLongRuns(doc);
    expect(runs(doc).map((run) => run.textContent)).toEqual([link]);
    expect(runs(doc)[0].style.getPropertyValue("overflow-wrap")).toBe("anywhere");
    expect(doc.querySelector("p")?.textContent).toBe(`Klicke hier: ${link} Danke`);
  });

  it("keeps a link a link", () => {
    const doc = messageDocument(`<a href="${link}">${link}</a>`);
    wrapLongRuns(doc);
    expect(doc.querySelector("a")?.getAttribute("href")).toBe(link);
    expect(doc.querySelector("a")?.textContent).toBe(link);
    expect(runs(doc)).toHaveLength(1);
  });

  it("handles several runs in one text", () => {
    const doc = messageDocument(`<p>${link} und ${link}</p>`);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(2);
    expect(doc.querySelector("p")?.textContent).toBe(`${link} und ${link}`);
  });

  it("leaves ordinary mail untouched", () => {
    const body = `<table><tbody><tr><th>Einzelpreis</th><td>14.988,00&nbsp;€</td><td>${"x".repeat(longRunLength - 1)}</td></tr></tbody></table>`;
    const doc = messageDocument(body);
    const before = doc.body.innerHTML;
    wrapLongRuns(doc);
    expect(doc.body.innerHTML).toBe(before);
  });

  it("leaves style sheets and SVG text alone", () => {
    const doc = messageDocument(`<style>.${"a".repeat(60)}{color:red}</style><svg><text>${link}</text></svg>`);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(0);
  });

  it("does not wrap a run twice", () => {
    const doc = messageDocument(`<p>${link}</p>`);
    wrapLongRuns(doc);
    wrapLongRuns(doc);
    expect(runs(doc)).toHaveLength(1);
  });

  it("still lets a search hit inside the run be highlighted", () => {
    const doc = messageDocument(`<p>${link}</p>`);
    // happy-dom gives a parsed document no images collection; browsers do.
    Object.defineProperty(doc, "images", { value: [] });
    wrapLongRuns(doc);
    highlightEmailDocument(doc, "confirm");
    expect(runs(doc)).toHaveLength(1);
    expect(runs(doc)[0].querySelector("mark")?.textContent).toBe("confirm");
    expect(doc.querySelector("p")?.textContent).toBe(link);
  });

  it("accepts a missing document", () => {
    expect(() => wrapLongRuns(null)).not.toThrow();
  });
});
