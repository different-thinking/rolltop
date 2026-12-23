import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { api } from "../../api";
import type { SecurityState } from "../../types";
import { SecuritySettingsPanel } from "./SecuritySettings";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const on: SecurityState = { two_factor_enabled: true, recovery_codes_left: 10, other_sessions: 1 };

describe("SecuritySettingsPanel", () => {
  let container: HTMLDivElement;
  let root: Root;
  const addToast = vi.fn(() => 1);

  beforeEach(async () => {
    vi.spyOn(api, "security").mockResolvedValue(on);
    container = document.createElement("div");
    document.body.append(container);
    root = createRoot(container);
    await act(async () => root.render(<SecuritySettingsPanel csrf="csrf" addToast={addToast} />));
  });

  afterEach(async () => {
    await act(async () => root.unmount());
    container.remove();
    addToast.mockClear();
    vi.restoreAllMocks();
  });

  const button = (label: string) => {
    const found = [...container.querySelectorAll("button")].find((entry) => entry.textContent?.trim() === label);
    if (!found) throw new Error(`no button "${label}"`);
    return found;
  };
  const click = (label: string) => act(async () => button(label).click());

  it("keeps new recovery codes on screen until the reader has saved them", async () => {
    vi.spyOn(api, "replaceRecoveryCodes").mockResolvedValue({ ...on, recovery_codes: ["aaaa-bbbb"] });
    vi.spyOn(api, "revokeOtherSessions").mockResolvedValue({ ...on, other_sessions: 0 });
    await click("New recovery codes");
    await act(async () => container.querySelector("form")?.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
    expect(container.textContent).toContain("aaaa-bbbb");
    await click("Sign out everywhere else");
    expect(container.textContent).toContain("You are signed in only here.");
    expect(container.textContent).toContain("aaaa-bbbb");
    await click("I have saved them");
    expect(container.textContent).not.toContain("aaaa-bbbb");
  });

  it("says so when the other sessions could not be ended", async () => {
    vi.spyOn(api, "revokeOtherSessions").mockRejectedValue(new Error("No connection"));
    await click("Sign out everywhere else");
    expect(addToast).toHaveBeenCalledWith("No connection", "error");
  });
});
