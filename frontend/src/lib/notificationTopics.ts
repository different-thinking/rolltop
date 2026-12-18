// File overview: What this browser is notified about. Mail and calendar
// reminders are two switches, chosen per browser: a phone may remind of
// appointments and stay quiet about mail. The server keeps the same choice on
// the push endpoint (`web_push_subscriptions.notify_mail`/`notify_calendar`),
// which is what decides what a push carries; this is the browser's copy, read
// at startup and by the in-tab fallbacks for a browser without Web Push.

export type NotificationTopic = "mail" | "calendar";

export type NotificationTopics = { mail: boolean; calendar: boolean };

export const noNotificationTopics: NotificationTopics = { mail: false, calendar: false };

export const allNotificationTopics: NotificationTopics = { mail: true, calendar: true };

/** anyNotificationTopic reports whether this browser is notified at all, which
 * is what decides whether it keeps a push subscription. */
export function anyNotificationTopic(topics: NotificationTopics): boolean {
  return topics.mail || topics.calendar;
}

/** withNotificationTopic is topics with one switch set. */
export function withNotificationTopic(topics: NotificationTopics, topic: NotificationTopic, on: boolean): NotificationTopics {
  return { ...topics, [topic]: on };
}

/**
 * parseNotificationTopics reads the stored choice. A browser that has never
 * stored one had the single switch that covered both, and keeps what it said:
 * "off" is nothing, anything else is everything.
 */
export function parseNotificationTopics(stored: string | null, legacyPreference: string | null): NotificationTopics {
  if (stored) {
    try {
      const value = JSON.parse(stored) as Partial<NotificationTopics> | null;
      if (value && typeof value === "object") {
        return { mail: value.mail === true, calendar: value.calendar === true };
      }
    } catch {
      // An unreadable value falls back to the switch it replaced.
    }
  }
  return legacyPreference === "off" ? noNotificationTopics : allNotificationTopics;
}

/** serializeNotificationTopics is the stored form parseNotificationTopics reads. */
export function serializeNotificationTopics(topics: NotificationTopics): string {
  return JSON.stringify({ mail: topics.mail, calendar: topics.calendar });
}

/**
 * NotificationScope is where the account menu's switches act. A browser chooses
 * for itself; inside the Android app they are the app's own choice for the
 * device, and Android may still refuse to show anything ("device-blocked").
 * "none" is an Android app that predates the choice, or one that only hosts
 * the agenda widget while the installed web app notifies: no switch is shown.
 */
export type NotificationScope = "browser" | "device" | "device-blocked" | "none";
