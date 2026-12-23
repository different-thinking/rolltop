import { beforeEach, describe, expect, it } from "vitest";
import {
  forgetComposeRecoveries,
  loadComposeRecovery,
  loadComposeTemplates,
  retainComposeUser,
  saveComposeRecovery,
  saveComposeTemplates
} from "./composeLocal";

const content = { to: "a@example.test", cc: "", bcc: "", subject: "Hello", body: "text", bodyHTML: "", fromIdentityID: 1 };
const template = { id: "t1", name: "Offer", subject: "", body: "text", bodyHTML: "", updatedAt: 1 };

describe("compose text kept in the browser", () => {
  beforeEach(() => {
    localStorage.clear();
    retainComposeUser(1);
  });

  it("goes at a sign-out, and the closing composer does not put it back", () => {
    saveComposeRecovery(1, "new", content);
    saveComposeTemplates(1, [template]);
    forgetComposeRecoveries(1);
    expect(saveComposeRecovery(1, "new", content)).toBe(false);
    expect(loadComposeRecovery(1, "new")).toBeNull();
    // Templates live nowhere else, so they wait for their owner.
    expect(loadComposeTemplates(1)).toHaveLength(1);
    retainComposeUser(1);
    expect(loadComposeTemplates(1)).toHaveLength(1);
    expect(saveComposeRecovery(1, "new", content)).toBe(true);
  });

  it("goes when somebody else signs in", () => {
    saveComposeRecovery(1, "new", content);
    saveComposeTemplates(1, [template]);
    saveComposeRecovery(12, "new", content);
    retainComposeUser(12);
    expect(loadComposeRecovery(1, "new")).toBeNull();
    expect(loadComposeTemplates(1)).toHaveLength(0);
    expect(loadComposeRecovery(12, "new")?.subject).toBe("Hello");
  });
});
