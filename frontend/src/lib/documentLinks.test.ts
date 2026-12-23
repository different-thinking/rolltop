import { describe, expect, it, vi } from "vitest";
import { documentLinkTarget, guardDocumentLinks } from "./documentLinks";

describe("documentLinkTarget", () => {
  it("opens web pages and mail addresses only", () => {
    expect(documentLinkTarget("https://example.test/a")).toBe("https://example.test/a");
    expect(documentLinkTarget("mailto:a@example.test")).toBe("mailto:a@example.test");
    for (const refused of ["javascript:alert(1)", "/settings", "settings", "//example.test", "https:/settings", "data:text/html,x", "", undefined]) {
      expect(documentLinkTarget(refused)).toBe("");
    }
  });
});

describe("guardDocumentLinks", () => {
  it("cuts the opened page off from this one until it is released", () => {
    const open = vi.fn(() => ({}) as Window);
    const win = { open } as unknown as Window;
    const release = guardDocumentLinks(win);
    expect(win.open("https://example.test/", "_blank")).toBeNull();
    expect(open).toHaveBeenCalledWith("https://example.test/", "_blank", "noopener,noreferrer");
    win.open("/settings", "_blank");
    expect(open).toHaveBeenCalledTimes(1);
    release();
    expect(win.open).toBe(open);
  });

  it("holds nothing back once overlapping guards are gone", () => {
    const open = vi.fn(() => null);
    const win = { open } as unknown as Window;
    const first = guardDocumentLinks(win);
    const second = guardDocumentLinks(win);
    first();
    win.open("/settings", "_blank");
    expect(open).not.toHaveBeenCalled();
    second();
    win.open("/settings", "_self");
    expect(open).toHaveBeenCalledWith("/settings", "_self", undefined);
  });
});
