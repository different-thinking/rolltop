import { describe, expect, it } from "vitest";
import { editorSafeContent, editorSafeHTML } from "./sanitizeHTML";

// This covers the wiring only. happy-dom stops walking a tree the moment
// DOMPurify removes something from it, which no browser does, so what is kept
// and what goes further in cannot be asserted here.
describe("editorSafeHTML", () => {
  it("passes the markup through the sanitizer", () => {
    expect(editorSafeHTML('<p onclick="x()">a</p>')).not.toContain("onclick");
    expect(editorSafeHTML('<iframe src="https://example.test/"></iframe>')).toBe("");
  });
});

describe("editorSafeContent", () => {
  it("hands over sanitized markup that is not part of the page", () => {
    const template = editorSafeContent('<p onclick="x()">a</p>');
    expect(template.innerHTML).not.toContain("onclick");
    expect(template.isConnected).toBe(false);
  });
});
