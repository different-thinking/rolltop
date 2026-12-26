// File overview: Pins what the message frame does with a loaded document: the
// steps in lib/ only help while the frame calls them, and in this order.

import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { EmailFrame } from "./ThreadView";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const number = "00340434161094021500000000000012";

let container: HTMLDivElement;
let root: Root;

beforeEach(() => {
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
});

afterEach(() => {
  act(() => root.unmount());
  container.remove();
});

// happy-dom does not load a srcdoc, so the frame is handed a parsed document
// and told that it has loaded.
function load(query: string): Document {
  act(() => root.render(<EmailFrame srcDoc="<p></p>" highlightQuery={query} />));
  const frame = container.querySelector("iframe")!;
  const doc = new DOMParser().parseFromString(`<!doctype html><html><head></head><body><p>Ihre Sendung ${number} kommt</p></body></html>`, "text/html");
  Object.defineProperty(doc, "images", { value: [] });
  Object.defineProperty(doc.documentElement, "clientWidth", { value: 362 });
  Object.defineProperty(doc.body, "scrollWidth", { value: 2640 });
  Object.defineProperty(frame, "contentDocument", { value: doc, configurable: true });
  act(() => {
    frame.dispatchEvent(new Event("load"));
  });
  return doc;
}

describe("EmailFrame", () => {
  it("lets an over-long run break and still marks a phrase reaching into it", () => {
    const doc = load(`"Sendung ${number}"`);
    expect(doc.querySelector("rolltop-run")).not.toBeNull();
    expect(doc.documentElement.hasAttribute("data-rolltop-break-runs")).toBe(true);
    expect(doc.querySelector("mark")?.textContent).toBe(`Sendung ${number}`);
  });

  it("loads the message again for other search terms", () => {
    load("Sendung");
    const before = container.querySelector("iframe");
    act(() => root.render(<EmailFrame srcDoc="<p></p>" highlightQuery="kommt" />));
    expect(container.querySelector("iframe")).not.toBe(before);
  });
});
