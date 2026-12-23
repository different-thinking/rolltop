import { describe, expect, it, vi } from "vitest";
import type { ContactPGPKey } from "../types";
import { saveMailedKey } from "./mailedKey";

const key = { email: "a@example.test", fingerprint: "NEW" } as ContactPGPKey;

function store(status: "new" | "same" | "different") {
  return {
    publicKeys: vi.fn(async () => ({ keys: [] as ContactPGPKey[] })),
    resolveContactPGPKeyImport: vi.fn(() => ({ status })),
    savePublicKey: vi.fn(async () => undefined)
  } as unknown as Parameters<typeof saveMailedKey>[0];
}

describe("a key that came in a mail", () => {
  it("replaces a saved one only when the reader agrees", async () => {
    const keys = store("different");
    const ask = vi.fn(() => false);
    expect(await saveMailedKey(keys, "t", key.email, key, ask)).toBe("different");
    expect(ask).toHaveBeenCalledOnce();
    expect(keys.savePublicKey).not.toHaveBeenCalled();
    expect(await saveMailedKey(keys, "t", key.email, key, () => true)).toBe("imported");
    expect(keys.savePublicKey).toHaveBeenCalledOnce();
  });

  it("is saved without a question when none is there, and not twice", async () => {
    const ask = vi.fn(() => false);
    expect(await saveMailedKey(store("new"), "t", key.email, key, ask)).toBe("imported");
    const same = store("same");
    expect(await saveMailedKey(same, "t", key.email, key, ask)).toBe("same");
    expect(same.savePublicKey).not.toHaveBeenCalled();
    expect(ask).not.toHaveBeenCalled();
  });

  it("is not saved when the saved keys cannot be read", async () => {
    const keys = store("new");
    vi.mocked(keys.publicKeys).mockRejectedValue(new Error("offline"));
    await expect(saveMailedKey(keys, "t", key.email, key, () => true)).rejects.toThrow("offline");
    expect(keys.savePublicKey).not.toHaveBeenCalled();
  });
});
