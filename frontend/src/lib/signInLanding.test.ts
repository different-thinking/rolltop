import { afterEach, describe, expect, it } from "vitest";
import { keepSignInLanding, takeSignInLanding } from "./signInLanding";

afterEach(() => window.sessionStorage.clear());

describe("where signing in leads", () => {
  it("keeps the address of a shared file and hands it out once", () => {
    keepSignInLanding({ path: "/calendar/file", search: "?android_share=session" });
    expect(takeSignInLanding()).toBe("/calendar/file?android_share=session");
    expect(takeSignInLanding()).toBe("");
  });

  it("keeps no other address", () => {
    keepSignInLanding({ path: "/mail", search: "?q=x" });
    expect(takeSignInLanding()).toBe("");
  });

  it("drops an address whose file the app has forgotten", () => {
    keepSignInLanding({ path: "/compose", search: "?android_share=session" }, 0);
    expect(takeSignInLanding(16 * 60_000)).toBe("");
  });

  it("does not lead off this app", () => {
    window.sessionStorage.setItem("rolltop:sign-in-landing", JSON.stringify({ url: "//example.test/x", at: Date.now() }));
    expect(takeSignInLanding()).toBe("");
  });
});
