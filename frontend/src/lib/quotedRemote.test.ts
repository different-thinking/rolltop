import { describe, expect, it } from "vitest";
import { hasParkedImages, parkQuotedRemoteContent, restoreQuotedRemoteContent } from "./quotedRemote";

function content(html: string): DocumentFragment {
  const template = document.createElement("template");
  template.innerHTML = html;
  return template.content;
}

function htmlOf(root: DocumentFragment): string {
  const holder = document.createElement("template");
  holder.content.append(root.cloneNode(true));
  return holder.innerHTML;
}

const quoted =
  '<blockquote class="rolltop-reply-body" style="background:url(https://img.example.test/0)">'
  + '<img src="https://img.example.test/1" alt="Logo"><img src="/relative"><img src="cid:part"><img src="data:image/png;base64,AA">'
  + '<p style="background:u\\72l(//img.example.test/2)">a</p><p style="color:red">b</p>'
  + '<img srcset="data:image/png;base64,AA 1x, https://img.example.test/3 2x"><table background="https://img.example.test/4"></table>'
  + "</blockquote>";

describe("parkQuotedRemoteContent", () => {
  it("leaves nothing in a quoted block that a browser would fetch", () => {
    const root = content(quoted);
    parkQuotedRemoteContent(root);
    for (const element of Array.from(root.querySelectorAll("*"))) {
      for (const name of ["src", "srcset", "background", "style"]) {
        expect(element.getAttribute(name) || "").not.toMatch(/example\.test|relative/);
      }
    }
    expect(root.querySelector('img[src="cid:part"]')).not.toBeNull();
    expect(root.querySelector('p[style="color:red"]')).not.toBeNull();
    expect(hasParkedImages(root)).toBe(true);
  });

  it("gives the sent message its references back", () => {
    const root = content(quoted);
    const before = Array.from(root.querySelectorAll("*")).map((element) =>
      ["src", "srcset", "background", "style", "alt"].map((name) => element.getAttribute(name))
    );
    parkQuotedRemoteContent(root);
    // A draft or a recovered copy passes through here again.
    parkQuotedRemoteContent(root);
    restoreQuotedRemoteContent(root);
    const after = Array.from(root.querySelectorAll("*")).map((element) =>
      ["src", "srcset", "background", "style", "alt"].map((name) => element.getAttribute(name))
    );
    expect(after).toEqual(before);
    expect(htmlOf(root)).not.toContain("data-rolltop-parked");
  });

  it("does not touch what the writer added outside the quote", () => {
    const own = '<div><img src="https://me.example.test/logo.png"></div>';
    const root = content(own);
    parkQuotedRemoteContent(root);
    expect(htmlOf(root)).toBe(own);
    expect(hasParkedImages(root)).toBe(false);
  });
});
