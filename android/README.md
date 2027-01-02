# Rolltop Android

This is a native Android wrapper for a Rolltop server. It gives Rolltop an installable Android app surface with WebView session persistence, background push notifications, Android contacts/file pickers, default mail app registration intents, Android share targets, and a server-driven update prompt flow.

## Build

```sh
./android/gradlew -p android :app:assembleDebug
```

CI uploads a release APK when signing secrets are configured; unsigned environments upload a debug APK for testing only.

## First Run

Enter the HTTPS URL for the Rolltop server, then sign in through the embedded WebView. Shared preferences hold the normalized server URL plus local route, notification-cursor, and update state. Credentials are not copied there; Rolltop session cookies remain in Android WebView cookie storage.

## Default Mail App

The app declares `mailto:` handlers and uses `RoleManager.ROLE_EMAIL` on Android 10 and newer to request the default mail app role. Older Android versions fall back to the system default-apps settings screen.

Rolltop still does not send SMTP mail from the Android shell. Compose actions are routed to the Rolltop `/compose` page.

## Share Targets

Android `ACTION_SEND`, `ACTION_SEND_MULTIPLE`, `ACTION_SENDTO`, and `mailto:` links open Rolltop compose with the available subject/body fields prefilled. Shared photos and files are streamed from their Android content URIs into the existing compose attachment pipeline, so they appear as real removable attachments and use the normal multipart send/draft APIs. Multiple streams and `ClipData` are supported.

The stream bridge is exposed only to the configured Rolltop HTTPS origin. It uses random, short-lived URLs intercepted for both page and service-worker requests inside the WebView; shared bodies are not logged or saved as separate attachment blobs by the Android shell.

The ordinary compose attachment and inline-photo buttons use Android's system file chooser as well.

## Calendar Files

The app offers itself for `.ics` files (`ACTION_VIEW` on a content URI, by calendar media type or, where the sending app names none, by file name). The file travels over the same stream bridge as a shared attachment and opens Rolltop's `/calendar/file` page, which shows the events. One is added through the ordinary event dialog, a file of several also as a whole, into the calendar the reader chooses; nothing is entered until the reader saves there or presses that button. Adding a whole file goes on when the app is left or closed; the calendar then shows how it ended. The server reads the file and does not keep it. *Sharing* an `.ics` to Rolltop still attaches it to a new message. The installed web app (PWA) does not offer itself for these files, so opening them needs this app even beside one.

## Android Contacts

Recipient fields always show a contact-picker button in the Android app. It opens the system email contact picker and returns only the address the user selected, without requiring broad contacts access.

Typed recipient suggestions initially come from Rolltop's saved contacts and recent correspondents for the current user. Recent addresses remain suggestions and are not imported into the address book. The compose suggestion panel also offers an explicit **Enable Android contacts** action. Only that user action requests Android's runtime `READ_CONTACTS` permission. Once granted, each typed query uses Android's email contact filter locally, caps the result set, and merges it with Rolltop suggestions by email address. Device contacts are not imported, persisted, or uploaded to the server. If access is denied, server suggestions and the single-address system picker continue to work.

## Notifications

Rolltop uses UnifiedPush for immediate background wakeups. An installed external distributor is preferred; on devices with Google Play Services, the embedded FCM distributor is the fallback. The embedded distributor accepts Rolltop's existing standards-based VAPID Web Push requests, so self-hosted servers do not need a Firebase project, `google-services.json`, or an FCM service-account secret.

An IMAP `IDLE` wake starts the normal incremental INBOX sync. Each newly stored arrival enters a durable, user-scoped event feed, and the server sends a wake to every registered endpoint. Due snoozes use a separate durable reminder feed and cursor. The Android receiver immediately enqueues unique WorkManager work, then fetches the authenticated feeds with the WebView session cookie. Push bodies are never trusted as account state.

The app also keeps a persistent, network-constrained 15-minute poll as a fallback for a missing distributor, delayed push service, or transient delivery failure. Its cursor is bound to the configured server and authenticated user. First registration establishes a silent baseline before publishing the endpoint, so existing unread mail is never replayed as thousands of new messages. Device endpoints are rotated when the server or signed-in user changes and are unregistered during logout.

A single arrival or reminder shows its sender and subject and opens that message. Multiple events use an expanded inbox-style notification and open All Mail. Single-message alerts offer Reply; alerts whose complete message set is present offer Mark read. Actions and destinations are bound to the normalized server and authenticated user that created the notification, and stale alerts are canceled on logout or server change. Before posting, the app makes a bounded best-effort warm-up request: message bodies use the side-effect-free `/api/messages/:id/prefetch` route, while multiple-message alerts warm the first All Mail page. Prefetching never marks a message read or queues an IMAP `\Seen` update.

Calendar reminders come through the same wake: the app reads `/api/notifications/calendar-reminders` with its own cursor and shows one notification per event, titled with the event and saying when it starts in the device's zone. The first read, which has no cursor yet, asks for what was recorded in the last hour (`?since=`) rather than starting silently, so the reminder whose push woke the app is not stepped over. Tapping it opens the calendar on that day; "Remind me later" takes the notification down and opens the calendar with the picker up (`/calendar/<day>?remind=<event id>`), where the reader chooses when. Without a working distributor a reminder waits for the 15-minute poll, and a reminder that came due before its event ended and is read after the end is skipped; a "Remind me later" set for after the end is still shown. Beside the server's installed calendar PWA, which reminds through the browser, calendar reminders start switched off here until the reader turns them on.

Mail and calendar reminders are two switches in the account menu, chosen for the device. The app uploads them with its endpoint so the server pushes only for what is switched on, and removes the endpoint when both are off. Every feed is still read, and a topic that is off only moves its cursor, so switching it back on announces nothing that arrived meanwhile.

Android 13 and newer require the runtime notification permission.

Push registration and polling rely on the WebView login cookie for the configured Rolltop server. If the session expires, the app stops notifying until the user signs in again. The Rolltop server also needs outbound HTTPS access to the selected distributor endpoint.

## Offline

The wrapper loads the same web app a desktop browser does, and the app's own
service worker is what makes it work offline: once the app has been opened
online since the update, a start without a network is answered with the stored
shell, the newest page of each mail list and the threads it warmed open from
IndexedDB, the calendar shows the weeks it saved, and events entered offline are
queued and sent when the connection is back. Nothing has to be switched on; the
WebView keeps the worker's caches and IndexedDB between launches.

The shell only has a say when nothing in the WebView could answer the first
page - before the worker is installed, or when it had nothing stored. It then
tells connectivity apart from a wrong address (`ConnectionFailurePolicy`): a
server that has served the app to this install before is shown as unreachable,
with Try again and the server form as the second choice, instead of being sent
back to the server form with "check the address".

## Agenda Widget

The app ships a home-screen widget, **Agenda**, meant to fill a page and to be
read at a glance: the coming two weeks, drawn dark, one line per appointment
with its start and its title in large type. It shows only what is there. A day
with nothing on it is left out, an all-day event is named once on the first day
the widget shows it (a week's holiday is one line, "Sat 24 – Sat 31", not
seven) and a day's all-day line names one of them and counts the rest. An
appointment that begins while another is still running -- the journey around
them included -- has its time drawn in red; the one it overlaps is drawn
plainly, so a long block with meetings inside it reads as the block and what
happens during it. An appointment of two hours or more says when it ends. A
timed event filling twelve hours of a day is drawn with that day's all-day
events, as the app does.

`AgendaWidgetModel` holds that arithmetic and mirrors
`frontend/src/features/calendar/mobileModel.ts`; change the two together. The
widget reads the same routes the calendar does with the WebView's session
cookie (`/api/calendar/calendars`, `/api/calendar/events`), so it shows the
calendars switched on in the app, with linked copies and travel blocks already
folded by the server. `AgendaWidgetWorker` renews the copy every 30 minutes,
when the refresh button is pressed and whenever the app is left; an inexact
alarm redraws it from the stored copy when it next changes on its own (an
appointment beginning or ending, midnight). The copy is the current user's
only: it keeps the fields the widget shows and nothing else, is never drawn for
another server, and is dropped on sign-out (where the push endpoint is
unregistered) and whenever the server answers that nobody is signed in.

Tapping an appointment opens the calendar on that day with the event's dialog
up (`/calendar/<day>?event=<id>`); the plus opens a new event
(`/calendar/<day>?new=1`). The app only follows a widget path that names a
calendar page of the configured server.

### With the PWA

A reader who uses Rolltop as an installed web app (PWA) can keep this app for
the widget alone, because Chrome on Android gives a PWA no widgets of its own.
Install the app, sign in once, and place the widget; the app need not be opened
again while the session lasts. `PwaHandoff` finds the server's PWA among the
apps that open its links: Chrome installs a PWA as a WebAPK that names the
server's host, and a browser names none.

- A tap on the widget opens the page in the PWA (`WidgetOpenActivity`), in the
  calendar app when it is installed (scope `/calendar`), otherwise in the mail
  app. A widget that is signed out opens this app instead, where signing in is
  what it needs.
- With the mail app installed (scope `/`), this app is only the widget's host.
  The calendar app alone does not count, because it notifies of no mail. It asks for no notification permission,
  registers no push endpoint and polls for no mail, because the PWA notifies
  and both would announce every message twice. A device that was registered
  before the PWA was installed keeps its endpoint until notifications for this
  app are switched off in the system settings; the poll stops on its next run,
and the widget's refresh starts it again once the mail app is removed.

## Updates

The updater checks:

```text
<server-url>/android/latest.json
```

Expected metadata:

```json
{
  "versionCode": 2,
  "versionName": "0.2.0",
  "apkUrl": "https://mail.example.com/android/rolltop.apk",
  "sha256": "optional lowercase hex sha256"
}
```

The app checks lightweight metadata whenever it enters the foreground and also uses persistent, network-constrained WorkManager scheduling. When `versionCode` is newer than the installed app, the APK is downloaded, optionally verified with `sha256`, and offered through an in-app dialog and update notification. A validated download is reused for the same version and remains available across app restarts, including when notification permission is denied.

Android does not allow a normal sideloaded app to silently replace itself. Users must confirm the install prompt, and may need to allow Rolltop to install unknown apps.

Update APKs must always use the Rolltop application ID, the offered version code, and a signing certificate compatible with the installed app. The client verifies all three before showing an install action. CI publishes `/android/latest.json` and `/android/rolltop.apk` into the server image only when all five repository secrets are configured:

```text
ROLLTOP_ANDROID_KEYSTORE_BASE64
ROLLTOP_ANDROID_STORE_PASSWORD
ROLLTOP_ANDROID_KEY_ALIAS
ROLLTOP_ANDROID_KEY_PASSWORD
ROLLTOP_ANDROID_CERT_SHA256
```

`ROLLTOP_ANDROID_KEYSTORE_BASE64` is the base64 encoding of the release keystore. `ROLLTOP_ANDROID_CERT_SHA256` is the release certificate's SHA-256 digest as printed by `keytool -list -v` for the keystore alias, or by `apksigner verify --print-certs` for a locally signed APK; CI pins it to prevent an accidental keystore change. Keep the original keystore backed up outside GitHub; losing it prevents updates to existing installs. Pull requests and untagged builds without these secrets still produce a debug APK artifact, but it is deliberately not published as a server update. Tagged builds fail when release signing is unavailable or only partially configured.

CI assigns a monotonic version code from `GITHUB_RUN_NUMBER`, verifies the APK signature, and reads the resulting APK metadata when writing `latest.json`, so the feed and APK cannot disagree. It copies the verified release APK and feed into `frontend/public/android` before Vite builds the production frontend; the Docker build therefore receives those exact signed files in `frontend/dist/android`. CI then extracts the files from the built image and compares their bytes, checksum, and APK version before publishing the image. Signing secrets and the keystore never enter the Docker build context. Android unit tests exercise the newer-version offer, same-origin APK, checksum, notification action, and destination-binding policies. Local builds default to version code 2; `ROLLTOP_ANDROID_VERSION_CODE` and `ROLLTOP_ANDROID_VERSION_NAME` can override it.

## Testing Server Updates

1. Configure the five signing secrets and deploy a CI-built server image.
2. Install its release APK. An app previously installed from the legacy debug build must be uninstalled once because Android cannot replace an APK signed by a different certificate.
3. Run and deploy a later CI build. Its version code will be higher.
4. Fully close and reopen Rolltop. It should download the same-origin APK and offer **Install**. Accept the one-time "install unknown apps" permission if Android requests it, then return to the update prompt or notification.

After that signing transition, later server APKs install in place and preserve WebView sessions and preferences.
