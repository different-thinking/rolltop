import { afterEach, describe, expect, it, vi } from "vitest";
import { decryptedHTMLDoc, decryptedMIMEAttachments } from "../../../plugins/client_side_pgp/frontend/crypto/pgp";

const mime = [
  'Content-Type: multipart/related; boundary="b"', "",
  "--b", "Content-Type: text/html", "",
  '<p>Hi</p><img src="cid:logo@x"><a href="cid:page@x">open</a><a href="https://example.test/">web</a>',
  "--b", "Content-Type: image/png", "Content-ID: <logo@x>", "", "png",
  "--b", "Content-Type: text/html", "Content-ID: <page@x>", "Content-Disposition: inline; filename=page.html", "", "<b>page</b>",
  "--b--", ""
].join("\r\n");

describe("attachments of a signed message", () => {
  afterEach(() => vi.restoreAllMocks());

  it("are documents of this origin only when they are pictures", async () => {
    const types: string[] = [];
    vi.spyOn(URL, "createObjectURL").mockImplementation((blob) => `blob:test/${types.push((blob as Blob).type)}`);
    const attachments = decryptedMIMEAttachments(mime);
    expect(attachments).toHaveLength(2);
    expect(types).toEqual(["image/png", "application/octet-stream"]);
    expect(attachments[1].contentType).toBe("text/html");

    const doc = await decryptedHTMLDoc(mime, attachments);
    expect(doc).toContain('src="blob:test/1"');
    expect(doc).not.toMatch(/href="blob:/);
    expect(doc).toContain('href="cid:page@x"');
    expect(doc).toContain('href="https://example.test/"');
  });
});
