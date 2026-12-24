import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError } from "../api";
import type { Bootstrap } from "../types";
import { endSession } from "./endSession";

const refusedToken = new ApiError(403, "bad csrf token");
const bootstrap = (signedIn: boolean) => ({ csrf: "new", user: signedIn ? { id: 1 } : null }) as Bootstrap;

describe("endSession", () => {
  afterEach(() => vi.restoreAllMocks());

  it("ends the session another tab opened since", async () => {
    const logout = vi.spyOn(api, "logout").mockRejectedValueOnce(refusedToken).mockResolvedValue({ ok: true });
    vi.spyOn(api, "bootstrap").mockResolvedValue(bootstrap(true));
    await endSession("old");
    expect(logout.mock.calls).toEqual([["old"], ["new"]]);
  });

  it("is done when another tab signed out already", async () => {
    const logout = vi.spyOn(api, "logout").mockRejectedValueOnce(refusedToken);
    vi.spyOn(api, "bootstrap").mockResolvedValue(bootstrap(false));
    await endSession("old");
    expect(logout).toHaveBeenCalledTimes(1);
  });

  it("fails when nobody can say whether the session is gone", async () => {
    vi.spyOn(api, "logout").mockRejectedValueOnce(refusedToken);
    vi.spyOn(api, "bootstrap").mockRejectedValue(new TypeError("Failed to fetch"));
    await expect(endSession("old")).rejects.toThrow("Failed to fetch");
  });
});
