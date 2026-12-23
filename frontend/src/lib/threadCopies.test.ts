import { describe, expect, it } from "vitest";
import { folderMessageIDs, openedThreadMessage } from "./threadCopies";

const first = { message: { id: 10 }, copy_ids: [10, 11, 12], folder_copy_ids: [10, 12] };
const second = { message: { id: 20 } };
const thread = [first, second];

describe("openedThreadMessage", () => {
  it("finds the drawn row itself", () => {
    expect(openedThreadMessage(thread, 20)).toBe(second);
  });

  it("follows a hidden copy to the message drawn in its place", () => {
    expect(openedThreadMessage(thread, 11)).toBe(first);
  });

  it("answers nothing for a row the thread does not hold", () => {
    expect(openedThreadMessage(thread, 99)).toBeUndefined();
  });
});

describe("folderMessageIDs", () => {
  it("takes along the copies in the same folder and leaves the others", () => {
    expect(folderMessageIDs(thread)).toEqual([10, 12, 20]);
  });
});
