import { describe, expect, it } from "vitest";
import {
  allNotificationTopics,
  anyNotificationTopic,
  noNotificationTopics,
  parseNotificationTopics,
  serializeNotificationTopics,
  withNotificationTopic
} from "./notificationTopics";

describe("notification topics", () => {
  it("keeps what the single switch said for a browser that never chose", () => {
    expect(parseNotificationTopics(null, null)).toEqual(allNotificationTopics);
    expect(parseNotificationTopics(null, "on")).toEqual(allNotificationTopics);
    expect(parseNotificationTopics(null, "off")).toEqual(noNotificationTopics);
  });

  it("reads a stored choice over the old switch", () => {
    const calendarOnly = { mail: false, calendar: true };
    expect(parseNotificationTopics(serializeNotificationTopics(calendarOnly), "on")).toEqual(calendarOnly);
    expect(parseNotificationTopics(serializeNotificationTopics(noNotificationTopics), "on")).toEqual(noNotificationTopics);
  });

  it("falls back to the old switch for an unreadable value", () => {
    expect(parseNotificationTopics("{not json", "off")).toEqual(noNotificationTopics);
    expect(parseNotificationTopics("null", null)).toEqual(allNotificationTopics);
  });

  it("sets one switch and leaves the other", () => {
    const calendarOnly = withNotificationTopic(allNotificationTopics, "mail", false);
    expect(calendarOnly).toEqual({ mail: false, calendar: true });
    expect(anyNotificationTopic(calendarOnly)).toBe(true);
    expect(anyNotificationTopic(withNotificationTopic(calendarOnly, "calendar", false))).toBe(false);
  });
});
