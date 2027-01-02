# AGENTS.md

## Project Notes

Rolltop V1 is a Go, PostgreSQL, Bleve, and local-blob email mirror. Keep all
user-owned data scoped by `user_id` at every layer: database rows, blob paths,
search documents, sync runs, and HTTP reads.

**`user_id` scoping is now the only tenant isolation there is.** Every tenant's
rows live in one database and one set of tables; there is no per-tenant file to
fall back on. A query that forgets its `user_id` predicate reads another
person's mail, so every method that touches user-owned data takes a `userID` and
resolves its handle through `dataDB`/`mustDataDB` — not because the handle
differs any more, but because that is what keeps the tenant visible at the call
site and in review.

## Rules For Future Agents

- SMTP sending and message moves exist and are supported; extend them rather than
  reintroducing the old prohibition.
- Remote delete exists in exactly one place: emptying a folder that carries the
  Trash role (`syncer.ExpungeFetcher`, `Service.StartEmptyTrash` and the
  scheduled `Service.StartTrashRetentionPurge`, which share `startTrashPurge`).
  Nothing else may flag `\Deleted` or expunge. It lists the folder live rather
  than trusting the mirror, proves `UIDVALIDITY` before deleting, and drops local
  rows only for the UIDs the server reports gone afterwards. Keep all four
  properties.
- **The expunge that takes a whole folder may only be asked for by the caller
  that means a whole folder.** IMAP without RFC 4315 offers one expunge and it
  removes every message in the folder carrying `\Deleted`. Emptying a Trash
  folder can live with that; a retention purge cannot, because the messages it
  did not name are mail that has not waited long enough or mail another client
  flagged and has not expunged yet. So every expunge carries a
  `syncer.ExpungeScope`, `ExpungeNamedUIDsOnly` refuses on a server with no UID
  EXPUNGE (`ErrSelectiveExpungeUnsupported`), and the refusal happens **before**
  anything is flagged — flagging first and finding out afterwards leaves exactly
  the residue the next plain EXPUNGE from any client deletes. A missing
  capability is not retried on a fresh login and does not spend a folder listing
  on a recount, because nothing was flagged to recount.
- **A schema change that starts deleting mail carries its own grandfathering.**
  The `0010-retention` migration writes every account that already exists an
  explicit `trash_enabled = 0` row, so an upgrade cannot begin permanently
  removing anybody's Trash from their mail server on a default nobody chose;
  the shipped default is the other way round and is carried by the *absence* of
  a row, exactly as the absence of a category row carries "delete nothing". Any
  future default that acts on mail by itself needs the same treatment.
- **The retention purge narrows what is deleted; it never widens it, and it
  never decides on its own what a folder holds.** `trashPurgeTargets` is the
  intersection of the live listing with the rows this mirror recorded arriving
  in that folder before the cutoff, and both halves are load-bearing: the mirror
  alone would delete by UIDs the server may have reassigned, and the server
  alone cannot tell mail that has waited out the policy from mail thrown away
  this morning. Mail the mirror has never seen is therefore never purged on a
  schedule — its stay cannot be measured — while emptying the folder by hand
  still takes all of it, which is the one place the sync start date is
  deliberately ignored.
- **The Trash clock is arrival, not the message date, and `messages.created_at`
  is what carries it.** A move is an IMAP MOVE, the source row reconciled away
  and a *new* row created in the destination, so a row in a Trash folder is as
  old as the message's stay in Trash rather than as old as the message. Nothing
  else can answer this: the Date header is when the mail was *sent*, so counting
  from it would delete a year-old newsletter the instant a category rule threw
  it away — which is the whole two-step promise (`nothing leaves a server until
  the Trash is emptied`) turned into a fiction — and IMAP's INTERNALDATE is
  preserved across a MOVE by every server that implements it, so it says the
  same thing. A change that made a move update the row's `mailbox_id` in place
  instead would silently repoint this clock at the message's original arrival;
  give the retention purge its own stamp in the same change if that ever
  happens.
- **A retention cutoff that resolves to nothing selects nothing, never
  everything.** `CategoryRetention.Cutoff` returns a bool beside the instant and
  every caller reads it, because a zero `ScopeFilter.Before` is "no filter" and
  would take the whole category rather than its backlog. An unrecognised unit is
  in that same class and is not read as days. A relative rule stores its own
  unit (`cutoff_count`, `cutoff_unit`) rather than a number of days, so six
  months is six calendar months and "30 days" and "1 month" stay two different
  rules.
- **"The pass ran" and "the folder is clear" are two different answers.** A
  purge takes a bounded number of messages and a server may refuse some of what
  it takes, so the Trash half asks the folder afterwards
  (`Store.TrashRetentionStillDue`) rather than trusting that having run means
  having finished. The question is scoped to the folder's own stored
  `UIDVALIDITY`, the rows a purge could actually name: counting mail left under
  an older generation would ask for a pass that can never come out clean.
- **One reader's retention pass is bounded by its own clock, and every rule
  shares one move plan.** The Trash half's budget starts when that reader's
  half starts, not when the sweep over all readers did, or everybody queued
  behind a reader with a very full Trash is skipped on every pass. The category
  half collects every rule into a single `trashPlanForMessages`, because a plan
  takes the tenant's exclusive foreground reservation and holds it until its
  runs land: a plan per rule meant the second rule waiting out the whole
  reservation timeout and then failing, so one rule applied per pass. For the
  same reason the Trash half runs *first* — it waits for its purges and gives
  the slot back, while the category half hands its moves to the background and
  leaves the slot held behind it. A busy slot is a postponed pass, never a
  logged failure: scheduled work yields to what the reader is doing.
- **A retention pass records that it ran even when it failed**
  (`MarkRetentionSwept`, written whatever the outcome). The alternative is a
  reader whose account errors being retried in a loop rather than on the
  interval. A pass that was cut short by the scope limit or the wall-clock
  budget instead leaves a mark far enough back to come round again on
  `retentionCatchUpInterval`, which is long enough for the moves it queued to
  land — resuming immediately would resolve the same messages again and queue a
  second move for them.
- **A dropped connection pauses a Trash purge; it never ends one.** Emptying a
  full Trash folder is tens of thousands of messages over many minutes, and a
  mail host closing that connection partway through is ordinary — Gmail does it
  routinely. Failing the run on the first one left the folder with almost
  everything still in it and made the user start over. A batch is therefore
  tried again on a fresh login (`emptyTrashBatchAttempts`, backing off between
  attempts), which is safe because it names the same UIDs and a UID the server
  has already removed reads back as gone rather than as an error; and one batch
  that exhausts its attempts does not stop the batches behind it. Only
  `emptyTrashBatchGiveUp` batches failing in a row end the purge, so a
  connection that is dead for good is not logged into once per remaining batch.
  Whatever did go is still reconciled locally. What the run reports is then read
  back from the folder rather than added up from the batches
  (`trashMessagesStillHeld`): a batch that failed after flagging its messages
  leaves them carrying `\Deleted`, and without UIDPLUS the only expunge
  available removes everything so flagged, so a later batch may have taken a
  failed one with it — uncounted, and otherwise reported to the user as mail
  that could not be deleted.
- **A move refused because the source folder no longer holds the message is the
  mirror's problem, not the move's.** The server, having selected the folder
  under the UIDVALIDITY the move proved, is giving the same evidence
  reconciliation acts on: the message has left that folder. Reporting it as a
  failed move produced a move the user could never complete — the stale row
  stayed, every retry asked the same question and got the same answer, and the
  "Move did not finish" notice (`unfinishedMoveRun`, up to
  `unfinishedMoveRunMaxAge` and with nothing to dismiss it) kept being renewed
  by the retry meant to clear it. So `syncer.IsSourceUIDGone` counts as handled
  rather than failed, alongside a row that was already gone — on the batched
  path and the lone-message one alike, or a drag of one message means something
  different from a drag of two. The move then marks that folder due for
  reconciliation (`noteMoveSourceLostMessage`) instead of listing it: the move
  is holding one connection for its whole run and must not open a second login
  to the same account, and a foreground move would otherwise keep the tenant's
  turn — and the browser request — for a full-folder UID listing. The refresh a
  move already queues for its source folder is what then removes the stale rows,
  through the one definition of "no longer on the server" that everything else
  uses.
- Read-state sync is intentionally allowed to update only the IMAP `\Seen` flag.
- **A folder job carries a name, not an account, so every account is asked for
  names only its siblings have.** `AutoMailboxNames` unions the folders of all of
  a user's accounts and the runner then reserves and syncs each name across every
  one of them, which is what lets a folder present on two accounts cost one job.
  The cost is that a Gmail account's `[Gmail]/Gesendet` was asked of three plain
  IMAP hosts, and each of them recorded a local folder row for it and then failed
  its **whole** run on the STATUS refusal — every poll, forever, for a folder it
  was never going to have, with the folders behind it in the plan left unvisited.
  Two things keep that from happening and both must stay: an account only accepts
  a requested name it already has (`accountMailboxName`, bypassed while an
  account knows no folders at all, so a first sync still works), and a STATUS
  refused because the folder does not exist (`syncer.IsMailboxGone`, recognized
  from the server's wording in `imapclient.mailboxMissing` because go-imap drops
  the NONEXISTENT response code) skips that folder instead of failing the run.
  That name match falls back to a case-insensitive one and returns the account's
  own spelling, because the union folds names to one spelling per name and an
  account whose folder differs only in case would otherwise be skipped forever
  over a folder it really has.
- **The skip drops the local row the name left behind, and says so when it
  cannot.** `DeleteUnsyncedMailbox` is the only place folder rows are ever
  deleted and stays narrow enough to be safe: a row goes only while it holds no
  message and no status has ever been read for it, which is the signature of a
  row created from a name nobody answered for. A row that survives that check is
  a folder this account really had and the server no longer has — mail is still
  mirrored under it — and skipping that silently would leave it stale forever
  with nothing said. So the run states it (`These folders are no longer on the
  server`) instead of returning it: a returned error puts the account into
  `RecordAccountSyncOutcome`'s backoff and reports it broken, which is what one
  deleted folder used to cost every other folder on that account.
- **A folder that keeps failing waits by itself**
  (`backend/syncer/mailbox_backoff.go`). The account's other folders go on, and
  the failure does not reach `RecordAccountSyncOutcome`, whose backoff would
  stop them all. Only a failure to connect or to log in is the account's
  (`AccountUnreachable`), and so is the third folder in a row that lost its
  connection with none answering in between (`recordMailboxConnection`): a
  server that takes the login and then hangs up was otherwise logged in to once
  per folder, on every poll, by an account that read as healthy. All folders of
  that account then wait a few minutes, and are judged anew after it. The inbox
  waits minutes where another folder waits hours, because new mail is waited for
  there. A folder skipped while it waits is said on the run, and so is one that
  failed, however the turn ended (`mailboxTurn.note`). A turn that did nothing
  but wait reports no outcome for the account. The wait ends early when the
  reader asks for a sync or saves the account (`RetryMailboxesNow`), and when the
  watch reports a change in the folder (`QueueWatchedMailbox`): that event is
  the only thing that would fetch the new mail before the next poll.
- **An upload ends with its connection** (`watchLiteralWait`). go-imap waits for
  the server's go-ahead on a channel nothing answers once the connection is
  closed, so a timeout alone left an APPEND, and the routine behind it, hanging
  for good. A LOGIN sends a literal too, as soon as the password holds a letter
  beyond ASCII. In `remote_imap_sync` a message the destination does not answer
  for costs its own time limit and not the routine's worker; the run ends there
  and the next one starts at the same message. A refused login is tried again after
  1, 6, 12, 24 and then every 48 hours (`remoteAuthenticationRetryDelays`),
  stored so that a restart goes on where the schedule stood, and only the reader
  cuts that pause short. A login the destination refuses is tried every hour,
  because its password belongs to the account and correcting it tells the
  routine nothing. A connection that broke during the login is not a refused one
  (`refusedLogin`; `googletoken.AuthError` wraps both).
- **`remote_imap_sync` leaves a message out only when it is the message**
  (`plugins/remote_imap_sync/backend/refusals.go`). One the destination never
  takes would hold up everything behind it, so the mail behind it is copied while
  it stays open, and it is left out and listed on the routine in the end. Four
  conditions keep that from losing mail. Only the server's own NO or BAD to that
  APPEND counts (`imapclient.AppendRefusedError`), never a timeout or a lost
  connection. A refusal about the destination (`NotTheMessage`: full, missing
  folder, temporary) never counts and ends the run. It takes five refusals over
  an hour. And the destination has to take **other** mail between the last two
  of them, because a server's wording is no proof: one that takes nothing
  leaves nothing out, and stops the routine once `maxOpenRefusals` wait. The
  position stays in front of the first open one, so what was copied behind it is
  known from the ledger and not fetched again (`refusals.due`). The upload is
  written by `appendAndReadAnswer` because `client.Append` drops the response
  code, and the whole answer of a server that refuses by size before it asks for
  the text.
- A move of many messages is one IMAP command, not one per message. Each message
  used to pay its own SELECT, UID SEARCH and UID MOVE — three network round
  trips against a server that also rate limits them — which is why a
  whole-filter delete took minutes and held the tenant's foreground reservation
  for all of it. `Service.moveMessagesInBatches` gathers the messages leaving one
  source mailbox generation and moves them together; three properties make that
  safe and must survive any change to it. One command names **one** source
  mailbox under **one** proven `UIDVALIDITY`, and names each UID once — so the
  walk starts a new gathering whenever either changes, and reorders a selection
  by source folder first, because a selection made in All Mail interleaves them
  by date and would otherwise batch nothing. Outcomes are read **per message**:
  a UID the server no longer has, a UID it refuses, and a UID it moved are three
  answers inside one command, and a batch the server refuses outright is settled
  by asking which of its UIDs are still in the source rather than by recording
  the refusal against all of them. And a message whose dispatch has been claimed
  is always dispatched and always recorded, even when the run is giving up — a
  claim nobody settles is a transfer the next attempt has to reconcile against
  the server. The gathering is bounded in bytes as well as in count, like every
  other batch that holds message content.
- What a move changed locally is settled once per batch, not once per message.
  `moveAnnouncer` owns both halves of that — the search documents the moved
  messages leave behind and telling the reader. A lone move still settles both
  the moment it lands. A run that did it per message spent a whole index commit
  on each document and asked every open view to reload thousands of times, and
  kept the All Mail cache re-warming itself for as long as it worked; between
  them that was most of what a large move cost everything else the reader was
  doing. Reconciliation removes its documents in one call for the same reason —
  emptying a Trash folder passes through it with everything the server confirmed
  gone.
- **A long operation reports on a pace, and reporting never costs more than the
  work.** Three separate things used to be spent per message and are now spent
  per interval or per batch, and each must stay that way:
  - The `sync_runs` progress row (`syncProgressReporter.step`, shared by the
    ordinary fetch, the sparse repair, and a move run). A folder being mirrored
    or repaired walks thousands of messages and steps over most of them, and a
    row write per step costs more than the step. The tally is still counted per
    message and never approximated; only publishing it is paced. Every boundary
    that ends a turn or a folder **commits** regardless of the pace, so what was
    mirrored is durable alongside the checkpoint proving it, and `FinishSyncRun`
    writes the full tally at the end whatever the pace withheld.
  - The chrome event stream (`syncEventMinInterval` in `apiEvents`). Each signal
    rebuilds the entire chrome snapshot — the folder list with its counts, the
    categories, the archive mapping — once per connected tab, against the same
    database the operation is competing with. Signals are lossy and the payload
    is a fresh snapshot either way, so a burst collapses into one rebuild per
    interval. The first signal after a quiet moment must still go out at once:
    something is waiting on it.
  - Reconnecting. A batch of moves and the batches of one Trash purge each hold
    a single login for their whole run (`MoveSession`, `ExpungeSession`); a
    handshake, TLS negotiation and LOGIN per batch is most of what those cost
    and is what mail hosts throttle. Each batch still selects its folder and
    proves its generation, so reuse costs nothing in safety — only the login is
    saved.
- **Offline is a reading mode, and everything it reads was saved for one user.**
  The browser can start and read mail and calendar while the server cannot be
  reached, from three stores, each scoped by `user_id` and dropped on sign-out
  and when another user signs in: the mail list pages in `localStorage`
  (`mailSnapshot.ts`), opened and warmed threads and calendar windows in
  IndexedDB (`lib/offlineStore.ts`, bounded per user and per kind in entries
  and in bytes, oldest first; dropped as well once the server answers that
  nobody is signed in, `clearOfflineMail`, so ending a lost device's session
  clears it the next time it is online), and the app shell the service worker keeps for
  a navigation the network cannot answer (`sw.js`, `SHELL_CACHE`). Four rules
  keep that honest. A saved copy answers only a request the browser could not
  deliver (`isNetworkError`, a fetch `TypeError`), never one the server
  answered - a 404 or a 500 is the server's word and is not contradicted by a
  copy. Warming threads for offline reading asks `/api/messages/:id?peek=1`,
  which renders the thread the way an open does and changes nothing: it does
  not mark the thread read, it does not acknowledge a snooze that has come
  back (the open deletes it, and returned mail heads the very page the warm
  asks for), and it never fetches from IMAP (`localMailOnly`, read by
  `rawMessageBytes`; a pruned body stays the preview the row carries). A warm
  is not an open, and it is forty threads per list load that nobody asked to
  read - without the flag it cleared every unread badge on the page, and
  without the IMAP gate it was forty body fetches against the account's
  connection and the host's rate limit.
  The shell is stored only when its startup data names a user, a shell with
  none (the login page) deletes it, and `forgetUserMail` tells the worker to
  drop it (`rolltop:offline-clear`) before the sign-out request can fail - the
  server marks the shell `Vary: *` so the worker stores a Response rebuilt from
  its text and the page's own security headers (`SHELL_HEADERS`), and the assets it names are pinned against the asset cache's
  eviction, because a shell whose script was evicted starts to a blank page.
  Exactly two writes queue: **creating a calendar event** and **sending a
  message** (the mail outbox, a rule of its own below). The event queues
  (`lib/calendarOutbox.ts`) because a create names no version to conflict
  with, so sending it later is the same request. The queue is per user, kept
  through a sign-out and dropped when another user signs in, sent in order by
  `useCalendarOutboxFlush` in App (so it goes whatever view is open), stopped
  at the first request the browser could not deliver or that a 5xx, 401, 408 or
  429 answered (`transientFailure`: a restarting backend is not a refusal), and
  an event the server refused stays with the refusal on it and is not sent
  again until the reader re-saves it - nor may it be re-saved while its create
  is on the wire (`inFlightLocalID`), or the edit is deleted with the entry the
  moment the older request lands. A waiting event is drawn in the week with a negative id
  (`pendingCalendarEvent`), cannot be dragged, and opens the same dialog, where
  Save restates the queued one and Discard removes it. The flush is the **only**
  sender: the dialog never creates a waiting event itself, because the moment
  the connection came back the dialog and the flush raced and the reader got
  the event twice, and the flush sends the queue's current input for an item,
  not the one its pass started with. A create the server accepted whose answer
  was lost is the one case the queue cannot tell from one never sent; closing
  it needs the server to accept a client-chosen identity for a create. Every
  other write - a move, a saved draft, an edit or delete of an event the server
  holds - fails with
  the connection named (`messageFromError`; a move only after the few
  attempts of `lib/deliver.ts`), and the banner in the shell
  (`OfflineBanner`, `useServerReachable`) says so first. Reachability is the
  browser's flag corrected by the last request (`lib/offline.ts`), because a
  captive portal reads as online while every request fails. The Android
  wrapper loads the same shell in a WebView, which runs the same service
  worker and keeps its caches and IndexedDB between launches, so the whole
  reading mode and the outbox hold there without wrapper code. The one thing
  the wrapper decides is what to show when nothing in the WebView could answer
  the first page - before the worker is installed, or when it had nothing
  stored - and `ConnectionFailurePolicy` keeps that from being the server form:
  a server that has served the app to this install before is unreachable, not
  wrong, so the reader gets "offline" with Try again, and the form only as the
  second choice.
- **A send has a name, and a name is mailed once** (`X-Rolltop-Request`,
  `compose_submissions`, `backend/web/compose_submission.go`). The name is
  claimed before SMTP is spoken to and marked sent afterwards, so asking again
  after a lost answer - or a restart - answers "sent" and mails nothing. The
  claim is released only when it is certain that nothing was delivered. A
  connection that broke off after the message was handed over
  (`smtpclient.DeliveryUnknownError`) is neither: it answers 409
  `send_unconfirmed` for that name from then on, and only the reader may send
  the message again, under a new name. The send runs on a context detached from
  the request, or a dropped connection would create that state by itself.
- **Mail sent without a connection waits in the browser** (`lib/mailOutbox.ts`,
  flushed by `useMailOutboxFlush` in App). It is per user, kept through a
  sign-out, dropped when another user signs in, and goes oldest first under the
  name of its first attempt - never through `lib/deliver.ts`. The offline store
  is the queue and the list in memory only draws it: each message is read again
  under a lock right before it goes, because another tab may have sent,
  discarded or opened it. Five properties stay. Nothing is evicted: a full
  outbox, or a browser that cannot keep it past the tab
  (`offlineStoreIsDurable`), makes the composer keep the message and say so.
  Only an answer about the message takes it out of line (`mailFailure`): a 5xx,
  401, 403, 408 or 429 leaves it waiting, and so does `send_deferred`, the
  server's word for an outgoing server that is down or answers "not now" and for
  a send that never got its turn (`sendCanWait`; a refused login is not one of
  them). The reason then stands on the message. A refused or unconfirmed message
  waits for the reader. A message open for editing is held, and leaves the
  outbox only once its edited version is sent or queued. While a composer has
  it open in any tab, the sidebar does not send it (`keepForEditing`). And text decrypted from
  an encrypted mail is never queued in the clear. Offline a new message opens
  with the identities of the last composer (`lib/composeLoad.ts`); a reply does
  not open, because its quote and the account it leaves from are the server's to
  say.
- **The calendar installs as an app of its own, and its scope is what lets it.**
  `calendar.webmanifest` (id `/calendar`) is linked from the calendar's pages
  (`webManifestPathForRoute`, `syncDocumentManifest`). Its scope is
  `/calendar`, never `/`: Chrome on Android counts a page as already installed
  when any installed app's scope covers its start_url, so with both apps
  claiming the origin the second one can never be installed there. The mail
  app keeps `/` because its pages share no narrower prefix, which means on
  Android the calendar has to be installed before the mail app - a reader who
  already has the mail app removes it, installs the calendar from `/calendar`,
  then installs the mail app again. The same scope is why the calendar's
  manifest carries no shortcuts to mail or contacts: a browser drops a
  shortcut outside its manifest's scope. Chrome's own menu entry is not enough
  for the second app either: up to Chrome 157 it calls an origin "already
  installed" as soon as any app on it is, whatever the scopes say. The page's
  own prompt is decided by the manifest's start_url instead, so the account
  menu offers it (`lib/installPrompt.ts`): the offer is held from before the
  first render, spent on one prompt, and dropped whenever
  `syncDocumentManifest` swaps the manifest, because an offer made for the
  other app would install the one the reader just left. It is held only on a
  page that shows the account menu (`useInstallMenu`, and the startup data
  naming a reader before it mounts): on the sign-in, setup and reset pages
  Chrome's own banner is the only way to install, and cancelling it there
  would leave none.
- **A calendar reminder is the provider's reminder, delivered; Rolltop never
  invents one and never writes one back.** `calendar_events.reminders` mirrors
  the popup reminders an event asks for (`store.EncodeCalendarReminders`:
  minutes, `default`, `none`, or empty for a row read before reminders were)
  and `calendars.default_reminders` a Google calendar's own default, so an
  event is reminded of exactly as Google Calendar or Outlook would -- email
  reminders are the provider's to send and are dropped. A row whose reminders
  were never read is rewritten once by the next sync whatever its version says,
  or it never gets any -- and the two providers need that done differently.
  Microsoft's window read revisits every row anyway, so its version skip asks
  `CalendarEventRef.RemindersRead` too. Google's sync is a delta that never
  revisits an unchanged event or calendar-list entry, so the version skip in
  its `applyEvent` cannot reach a row Google does not send again; the
  `0019-calendar-reminders` migration therefore clears the Google cursors
  (`calendars.sync_token`, `google_calendar_sync.sync_token`) and the next
  poll is the full read a cursor expiry already costs. The scheduler
  (`Store.RecordDueCalendarReminderEvents`, driven by
  `calendar_reminder_scheduler.go`) records a reminder once per (event, start,
  minutes), which is what makes a pass idempotent and lets a moved event remind
  again; it reads only the calendars drawn in the week, never a travel block, a
  copy of a linked pair, a cancelled or a declined event, and never fires more
  than `calendarReminderLateWindow` late -- the first pass after an upgrade must
  not fire a day's worth of reminders at once. An all-day event's reminders
  count back from midnight of its date in the event's (then the calendar's)
  zone, not from the UTC midnight it is stored at. Delivery is the snooze shape:
  a durable feed, a cursor per push endpoint (`last_calendar_reminder_event_id`,
  started at the high-water mark so enabling notifications does not replay the
  day), one push per reminder with the event's bounds in the payload so the
  service worker says the time in the reader's zone, and
  `/api/notifications/calendar-reminders` for a browser without push and for
  native clients. A sync that landed and every calendar write wake the loop
  (`notifyCalendarChanged`), so an event entered five minutes ahead is reminded
  of rather than waited out. The notification carries "Remind me later" and
  "Dismiss": dismissing closes it and nothing else, and putting it off opens
  the calendar with the picker up (`?remind=<event id>`,
  `ReminderSnoozeDialog`) because a notification has two fixed buttons and the
  reader chooses the time. That wait is Rolltop's own, one per event
  (`calendar_reminder_snoozes`, `Store.SnoozeCalendarReminder`,
  `POST /api/calendar/events/:id/remind`), fires through the same feed with
  the snooze's id in the row's key so it can land on the provider's minute,
  fires however late it is because the reader asked for it by name, and is
  dropped unfired when its event is gone. The calendar asks once per user and
  browser whether this device should remind (`reminderPromptKey`); the answer
  goes to the account menu's calendar reminders switch and never to the mail
  one, and a browser that refused notifications is not asked. Mail and
  calendar reminders are two switches per browser (`lib/notificationTopics.ts`),
  and the server holds the same choice on the endpoint
  (`web_push_subscriptions.notify_mail`/`notify_calendar`): every delivery path
  skips an endpoint for a topic it is off for without moving its cursor, so
  switching a topic back on lifts that cursor to the high-water mark in the
  same statement (`SaveWebPushSubscriptionWithTopics`) rather than replaying
  what arrived while it was off. A save that names no topics -- an Android
  app from before the choice -- keeps the endpoint's choice. The Android app
  holds the same two switches for the device (`RolltopPrefs.notificationTopics`,
  set from the account menu over the bridge, `notificationScope` in App) and
  uploads them with its endpoint, deleting the endpoint when both are off. It
  reads every feed whatever it is told to show, and a topic that is off only
  moves its cursor (`NativeNotificationTopics`): the new-mail cursor is what
  names the signed-in user to the push registration and to a notification's
  tap, and a cursor left behind would replay everything the day its topic is
  switched back on. Calendar reminders reach the app through the same feed a
  browser without push reads (`CalendarReminderPoller`), worded as the service
  worker words them (`CalendarReminderPolicy`, keep the two in step). The
  app's first read starts from `?since=` an hour back, not from the feed's
  silent high-water baseline (`Store.CalendarReminderCursorSince`): that read
  is usually the one a reminder's push woke, and a baseline would step over
  the very reminder that woke it. `since` delivers however stale what it
  finds is, so a client asking for it filters what is over itself
  (`stillWorthShowing`); a browser keeps the silent baseline.
- Anything in the frontend waiting on work the server will announce waits on the
  announcement, not on a timer: `waitForChromeEvent` (`chromeEvents.ts`) is that
  wait, and the interval passed to it is the fallback for the announcement that
  never comes. A queued move that slept its full interval regardless kept rows
  hidden for seconds after the move they were hidden for had already finished.
  It also takes a floor, and a waiter that polls the server needs one: the work
  announces itself *while* it runs, not only when it finishes, so waking on
  every announcement turns a five-second poll into several a second for as long
  as the work lasts — against the database the work is competing with, which is
  the cost this whole area exists to remove.
- **Returning to a list puts it where it was left** (`lib/scrollMemory.ts`,
  called from App's `navigate`). The document is what scrolls, shared by the
  list and an open message, and every in-app return - Back, Delete, Archive,
  Send - pushes the `back` URL rather than stepping history, so the browser's
  own restoration never runs: the list used to remount at the offset the reader
  had scrolled the *message* to. A push to the view the current route was
  opened from restores that view's remembered offset, opening a message or the
  composer starts at the top, and every other push leaves the page where it
  is. The offset is remembered under the opened route's `back` as well as the
  address bar's URL, because the list spells its own return and the return
  pushes that spelling - and only a list may write under a `back`, or a
  message moving on to the composer, or a notification opening mail from the
  calendar, hands the list somebody else's offset. A history step remembers
  the offset the last scroll event reported, not `window.scrollY`: a browser
  may have restored the entry it is stepping to before popstate fires.
- Settling a claimed message transfer outlives the context that failed it
  (`context.WithoutCancel`), on the failure path as much as the success path.
  A batch is claimed before it is dispatched, so one cancelled request strands
  every claim in it, and a dispatch this process owns but never finished is not
  reconcilable by anything short of a restart — the messages behind it refuse
  every later move until then.
- **A frontend plugin may draw a page of its own, and only under `/apps/`.**
  `RuntimeAppView` (`appViews` in `frontend/src/plugins/runtime.ts`) lists a
  page under the sidebar's Organizer heading and renders it through RouteView.
  The whole `/apps` subtree is claimed by `mailRouteView` and by the server's
  `spaRoutes` rather than each plugin's path, because plugins load after the
  first render: a path that is mail until its plugin arrives would draw the mail
  list and then swap it out. A view outside the subtree, or a second claim on a
  path, is refused rather than guessed.
- **The recipe box reads only what the reader sent themselves, and believes only
  what the page says about itself** (`plugins/recipe_box`). A mail is read for
  links only when one of the reader's own addresses sent it and -- unless they
  relaxed it -- only their own addresses received it (`isNoteToSelf`); mail from
  any other address is never read, whatever it links to, and Sent, Drafts,
  Trash, Junk and Gmail's system folders are never read at all. The test reads
  the `From` header and nothing proves it: a forged one the provider did not
  send to Junk is accepted. That is a decided limit, not an oversight --
  requiring a Sent copy would miss every note from a client that keeps none --
  and what a spoof can reach is bounded to one guarded fetch per link, a card
  of text and a sniffed raster image, and the move of that mail. A link is a recipe only
  when its page publishes a schema.org `Recipe` (JSON-LD or microdata); a page
  that does not is a preview the reader can file by hand, never a guess. A
  declared `Recipe` that names the dish but carries neither ingredients nor
  steps -- hr-fernsehen.de prints every recipe that way -- is completed from the
  lists under the page's own "Zutaten"/"Zubereitung" headings
  (`recipe.fillFromCopy`); those headings never make a page a recipe by
  themselves, and a block with ingredients or steps of its own is never read
  there. Every
  fetch goes through `remoteimages.SafeDialContext` with no proxy, cookie or
  referrer and is bounded in time and bytes, a picture is stored only as a
  raster type sniffed from its bytes and served with `nosniff` and a sandboxing
  CSP, and the fetch never runs inside a sync turn -- the stored-message hook
  only wakes the plugin's own loop. Filing is a move into the account's own
  recipe folder, created through `MailFolderHost` and taken out of All Mail
  only when the box created it; a mail is filed once and never again, because a
  reader who drags it back has answered for it. Nothing runs for a reader
  without a settings row: switching the plugin on for an installation moves
  nobody's mail.
- **Everything else the reader mailed themselves is a note, and a note's shelf
  is what its page says it is** (`recipe.Classify`): a platform that holds one
  kind of content answers first (YouTube is video, whatever else a page of it
  declares), then the schema.org types the page publishes, then its `og:type`,
  then a shop's or news site's platform, otherwise a plain link -- the same
  rule as the recipe test, never a guess from words. Filing notes is its
  own switch and **off by default** (`notes_move_enabled`): a reader who agreed
  to have recipe mails moved did not agree to have the rest of their notes
  moved. A note waits for every page it links to (`awaitsPage`) before it is
  filed, so a mail is never put in the notes folder and then turns out to have
  carried a recipe.
- **The recipe box's shopping list takes ingredients by index, never by text
  the browser sends** (`plugins/recipe_box/backend/shopping.go`). The server
  reads the line out of the reader's own recipe (a recipe of another
  reader is a 404), refuses an index that is a section heading or out of range,
  and records recipe, title, section and line as the item's source. Sections are
  the short lines without numbers ending in a colon that sites write into
  `recipeIngredient` (`recipe.IngredientSections`); the stored list is never
  rewritten for them.
- **The shopping list adds up what is the same thing to buy, and nothing
  else.** Which lines meet is `recipe.ParseIngredient`'s `Key` alone: name
  compared loosely, unit compared by kind (grams with kilograms, millilitres
  with litres, every other unit only with itself). A line without a readable
  amount never adds to one with an amount. A line already behind an item still
  to buy is not counted twice, and items in the cart are never added to. Every
  change that merges takes the reader's advisory lock (`beginShopping`). Rows
  written before migration `004_shopping_merged` carry an empty `merge_key`
  and are folded on first touch (`foldLegacyShopping`); a build that writes
  items without a key would have them folded again.
- **A recipe is planned by shopping for it and unplanned by cooking it**
  (`planned_at`, set in `addShoppingEntries` in the same transaction as the
  lines). Buying ingredients never ends a plan. Planning clears `cooked_at`
  and cooking clears `planned_at`, so the two are never set together; the API
  only unplans by hand (`planned: false`), it never plans without a shopping
  list.
- **Deleting a recipe is not saying it was no recipe** (`apiDeleteRecipe`,
  `recipes.deleted_at`). Any recipe can be deleted, cooked or not, and its mail
  goes to Trash with it through `trashMail`, the one loop a note's Delete uses
  too. The mail goes first and the recipe after it, so a refused move leaves the
  recipe listed; a mail that also names another live recipe is kept
  (`recipeMailsToTrash`), because deleting one recipe must not throw away the
  mail another came in. The row stays
  as a marker and every shelf, read and write skips it, because the mail that
  shared it still names it: `carriesRecipe` keeps it a recipe mail, so it never
  turns up as a note, and only `carriesLiveRecipe` -- what decides filing --
  lets it go. Dropping the row instead would have moved every deleted recipe's
  mail onto the Notes shelf. Adding the link by hand (`restoreRecipe`) is the
  only way back.
- **A note is its mail, so deleting the mail anywhere deletes the note**
  (`ObserveMessageMove` in `plugins/recipe_box/backend/observe.go`). A move into
  Trash dismisses the note once no copy is left outside Trash, Junk, Sent and
  Drafts (`copyHoldsNote`); a copy still in a folder the reader reads keeps it.
  It only ever dismisses -- restoring the mail does not bring the note back, as
  after the note's own Delete. The mail a note opens is a copy that holds it,
  never the Sent or Trash copy while another exists, because the mail view's
  Delete acts on the folder of the copy it opened. It opens with the notes as
  its way back (`messageURL`'s `back`), and the notes page leaves the note out
  the moment the reader files its mail into Trash (`messageFiledTo` in
  `RuntimeAppViewContext`), not when the move behind the undo window lands.
- **A plugin's stylesheet is asked for until it arrives.** Its module and its
  stylesheet are two requests, and a page can get the module without the
  stylesheet - a dropped connection, a server busy for a moment. The module
  then draws its markup unstyled for as long as the page lives, which on a
  phone was the spam marker spelt out across every row. A `<link>` never
  retries, so `syncPluginStylesheets` (`plugins/pluginStyles.ts`) replaces a
  failed one with a new element on a backoff, when the connection comes back,
  and on every plugin reload; and the asset route answers a store it could not
  ask with a 503, never the 404 that means the plugin is off.
- Do not accept `user_id` from normal browser routes.
- Admin routes may manage local users, but must not expose other users' mail.
- **`Server.loginUser` is the only thing that opens a session, and it is what
  asks for the second factor** (`backend/web/two_factor.go`). Password sign-in,
  the end of a password reset and a plugin's `LoginUserID` all go through it;
  `issueSession` has no other caller but the code check behind it. A new way to
  sign in calls `loginUser` and reads its answer, because "signed in" and "the
  code is still missing" are two outcomes. The waiting sign-in is a signed
  cookie bound to the password hash, not a row and not a session, so nothing
  that checks for a session can mistake it for one. A code counts once
  (`ClaimTwoFactorStep`), and a store that cannot be read is an error, never a
  user without a second factor.
- **A session alone may not change who can get into an account.** The recovery
  address, two-factor settings, creating users, setting another user's password
  and switching off their second factor all go through `confirmPassword`; the
  only stand-in for the password is a sign-in younger than `freshSignIn`, for
  readers whose provider is their login. An administrator cannot switch off
  their own second factor through the admin route.
- **Signing somebody out ends every way that device had into the mail, not its
  session alone.** A push names sender and subject and needs no session, and an
  app connected through a plugin reads with a token of its own, so a new
  password, "Sign out everywhere else" and switching on two-factor sign-in all go
  through `endUserAccess` (sessions and push endpoints, but for the device that
  asked) and `revokePluginAccess` (`plugins.UserAccessRevoker`). A new kind of
  access to an account joins one of the two. An open password-reset link ends
  with the password or the recovery address it was sent for
  (`spendPasswordResetTokens`).
- **Every password or code check charges its limit before it does the work**
  (`backoffGate.reserve`, given back by `refund` or `recordSuccess`). Checking
  first and counting afterwards let any number of parallel guesses through on
  one attempt. The sign-in gate counts per client address, so a success there
  forgives only the failures made against the same account
  (`recordSuccessFor`): forgetting the address would let anybody with an account
  of their own guess at the others for free. Argon2 runs in a fixed number of slots (`auth.ErrBusy` answers
  503) because 64 MB per guess is otherwise the caller's to multiply, and the
  client's address comes from `Server.clientIP` alone, which believes
  `X-Forwarded-For` only from `ROLLTOP_TRUSTED_PROXIES`.
- **What came in by mail is never a document of this origin.** Attachments,
  blobs and remote images are served through `setMailResourceHeaders`, which
  keeps a short list of types a browser may show and sends everything else as
  `application/octet-stream` under a sandboxing policy; the sender's own
  `Content-Type` never reaches the response. Markup that enters the app's own
  page rather than the sandboxed mail frame - quoted mail in the composer, a
  signature - passes `sanitizeComposeHTML` on the server and `editorSafeHTML` or
  `editorSafeContent`, the same gate handing over a tree, in the browser. Both are allowlists read with a parser; do not add a pattern that
  removes one more bad thing.
- **Answering a message fetches nothing from its sender** (`lib/quotedRemote.ts`).
  The editor is part of the app's page, so a picture in quoted mail is loaded by
  the reader's own browser, past the message view's block. Everything written
  into the editor passes `composeEditorContent`, which parks the references of
  quoted and forwarded mail, whichever client quoted it; `prepareComposeHTML` puts them back into what is
  sent. Untrusted markup is taken apart in a `<template>` and nowhere else: an
  element created by the page loads the pictures put into it, attached or not.
- **A `<link>` in a mail is a stylesheet or it is gone** (`removeLinkElements`):
  a connection hint is governed by no content policy.
- **Only an over-long run of a message may break anywhere, and only while the
  message is wider than its frame** (`wrapLongRuns` and `fitLongRuns`,
  `lib/emailLongRuns.ts`). The message frame does not scroll, so a written-out
  link of several hundred characters stretches its table and cuts off every line
  of the mail. `overflow-wrap:anywhere` on the whole body is not the short way
  to the same thing: it takes the minimum width from every column and breaks
  prices and headings in the middle of a word. A run in a mail that fits loses
  its column width the same way, so the width is asked again on every resize.
- **Pictures of a mail are found and routed in the tree a browser builds, never
  in its text** (`remoteimages.Extract`, `remoteimages.Replace`). A comment, a
  text field, an end tag or an SVG style sheet shows a pattern another document
  than the browser lays out, and the picture it misses is loaded from the sender
  past every block rule. `Replace` writes the body out again and repeats until
  the result reads as itself; a body for which that fails is shown without
  pictures (`routeRemoteImages`), never with the ones nobody could check. CSS is
  read by `backend/cssref` alone: an address needs no `url(` in it.
- **One reader decides where a tag of a mail ends and what it carries**
  (`backend/htmltag`) for the passes that work on the text of a body. A pattern
  of its own in one of them sees another tag than the rest. A tag taken out of a
  body leaves `removedTag`, or the text around it joins into one that was already
  filtered.
- **A link in a previewed document opens a web page or a mail address, cut off
  from the app** (`lib/documentLinks.ts`). The PDF library opens outline entries
  with a bare `window.open` and has no setting for it, so the guard holds
  `window.open` while the viewer is up.
- **Reading what a sender attached costs no more than its size.** A calendar
  object is parsed on every fetch; a lookup or a search that repeats per part of
  a name or per open component grows with the square of it.
- **A remote image is fetched when somebody looks at it, not before**
  (`remoteImageURLs`, `handleRemoteImage`). Rendering a thread only writes the
  address down; the browser asking for `/remote-images/<hash>` is what makes the
  server fetch it. Fetching on arrival told every sender that the address is
  live, about mail nobody had opened, and rendering is not opening either: the
  offline copy and the prefetched neighbour render too. A picture that got no
  route is held back (`routeRemoteImages`), never left at the sender's address.
  The route redirects to
  the sender's address only for a request that is a picture's (`asksForImage`),
  or it would be an open redirect under Rolltop's name.
- **A saved mail password belongs to the server it was entered for**
  (`loginEndpoint.same`). Changing host, port, user name or TLS of a mailbox or
  an outgoing server asks for the password again, or whoever holds a session
  could have it sent to a server of their own. A password never travels without
  TLS to a server outside the local network. Every IMAP connection decides that
  by the address it reached (`plainLoginAllowed`, `netguard.LocalAddress`),
  never by the server's name: a name that sounds local can resolve to a public
  server. Saving an account asks the same (`mailHostIsLocal`) so the reader
  hears about it in the form.
- **What a mail server announces is not what Rolltop allocates.** go-imap takes
  a literal's size from the server, so every connection is made by
  `newBoundedClient`, which sets the limit through the client's unexported
  reader (`TestLiteralLimitIsInForce` fails if a new version moves it, and a
  connection without the limit is refused) and refuses any literal before login.
  A refused literal ends its connection: go-imap reads on, and what follows is
  the text of a mail. A message above the limit is therefore left out by its
  reported size before its body is asked for. SMTP replies are bounded per reply.
  `ROLLTOP_BLOCK_PRIVATE_MAIL_SERVERS` is checked at dial time on the resolved
  address (`netguard.MailDialControl`); new dialers to a server a user names
  set it too. `netguard.Private` is the one list of addresses that are not
  public.
- **Helper programs and Office files read a sender's bytes on a budget**
  (`backend/mailparse/extract_limits.go`): bounded output, inflated size and
  time per message, shared by the search index, the invoice reader and the
  ticket reader, and a helper starts with an empty environment and a fixed
  memory limit. The server
  marks itself undumpable (`procguard.Protect`), because a helper runs as the
  same user and could otherwise read the master key out of `/proc`.
- **A logo or a trusted sender is only as good as the From line.** A brand logo
  is drawn and looked up only for mail whose receiving server reported a DMARC
  pass for the shown sender under its own name (`senderDomainVerified`), and only
  for hosts known to write that result into every message (`stampingHosts`):
  elsewhere the only result may be the sender's own. It is always looked up for
  the registered domain - a subdomain can be one per recipient. "Always show
  images from this sender" does not apply to mail with a DMARC fail. A pass needs proof of who
  wrote it, a fail does not (`mailparse.DMARCFailed`).
- **An address is shown readably, and lookalike letters are named**
  (`lib/addressDisplay.ts`, `components/EmailAddress.tsx`). Punycode is decoded
  for display only; what is sent, compared or copied stays the original. The
  warning names the letters and blocks nothing. In a display name only
  characters that hide something count, or every emoji would warn. The table of
  confusables is Unicode's (`lib/unicode`, licence under `public/licenses`).
- **A PGP key that came with a mail proves nothing about its sender.** A learned
  key (`keystore.LearnedKeySource`) is stored only for an address without one,
  never replaces another, and a signature matching it reads "Key not confirmed",
  not "verified". Saving a key through the API is the reader's act and marks it
  chosen (`ChosenKeySource`); a key out of a mail is saved through
  `saveMailedKey` alone, which asks before it replaces one. A blob URL is a
  document of this origin: attachments of a decrypted message get an image type or none, and only `img` may point at
  them.
- Do not log app passwords, IMAP passwords, OAuth access or refresh tokens,
  authorization codes, session tokens, or raw message bodies.
- **The SMTP conversation is recorded and shown to the user whose mail it is**
  (`backend/smtplog`, the panel on the outgoing-server settings page). A failed
  send used to exist for that user as one sentence in the composer, with the
  reply that named the reason -- the `535`, the missing `STARTTLS`, the port
  that answers nothing -- written only to a container log a hosted operator
  cannot read. Three properties keep that safe and must survive any change to
  it. Redaction happens in the recorder, not at its call sites, so no future
  caller can forget it: an `AUTH` command keeps its mechanism and loses its
  payload, the base64 blobs of the exchange are recorded as having been sent
  and never as what they held, and a message payload is recorded as a byte
  count -- the prohibition above is not relaxed because the text came off the
  wire. Every read names a user, and a session id belonging to somebody else
  reads back as a session that does not exist. And the tail is bounded per user
  and lives only in memory: it is a diagnostic aid, dropped on restart, never a
  row in the database.
- `smtpclient` speaks the SMTP exchange itself rather than driving `net/smtp`,
  and that is the whole reason the transcript exists. `net/smtp` performs the
  `STARTTLS` upgrade inside itself and hands the plaintext to a connection no
  wrapper can reach, so everything after the upgrade -- the second EHLO, the
  `AUTH` result, the reply to `MAIL FROM` and to the message -- is invisible to
  anything layered under it. The SASL loop still runs against a `net/smtp`
  `Auth`, so `PlainAuth` and the XOAUTH2 mechanism are unchanged; do not
  reintroduce `smtp.Client` for the sending path. The connection test
  (`Sender.Verify`) is that same login stopped before `MAIL FROM`: a test that
  offers a message would deliver one, and pressing a button in settings must
  not write to anybody.
- **Forwarding with a chosen sender reads a mailbox Rolltop does not mirror,
  and only reads it** (`plugins/forward_relay`). It is the procmail
  `formail -i "From: ..."` plus `!` recipe: the original goes out byte for byte
  below its header with `From` replaced, for recipients (DATEV's upload mail)
  that accept only a registered sender. Three properties keep it safe. The
  watched folder is selected read-only and nothing is ever flagged, moved or
  expunged there -- this is not a second door to remote writes. A rule starts at
  the end of the folder when it is saved and restarts at the end after a
  `UIDVALIDITY` change, so years of mail already in the box are never sent on.
  And a message is decided once (`plugin_forward_relay_messages`), the position
  moves only over the decided prefix so a retrying message holds everything
  behind it, and a copy carrying the rule's own `X-Rolltop-Relay` token is never
  sent again -- nor is a delivery report, an automatic reply or mail the
  receiving server called spam, because the copy goes out under the reader's
  own sender. Only the server's answer to a message counts as an attempt on it;
  an outage waits with backoff and costs no mail. Nothing of the mail enters the
  mirror, the blob store or search. What goes wrong is mailed to the rule's
  owner (`notices.go`, through `plugins.UserNoticeHost`), and the host decides
  the address, not the plugin: `syncer.SendUserNotice` sends only to the
  reader's primary address, from the first of their identities that can send,
  so a plugin can say what it likes and still never mail anybody else. Each
  notice is recorded as sent only after the host accepted it, and goes the way
  the reader's own mail goes rather than over the rule's outgoing login -- the
  connection that failed cannot be the one to say so. A notice lands in the
  primary inbox, which a rule may be watching, so it carries
  `plugins.UserNoticeHeader` and the relay never sends one on: it names the
  subjects, senders and errors of what failed.
- **Text a provider hands over is stored through `trimLimit` or `clipText`, and
  its ids through `providerID`** (`backend/store`). An event's notes are written
  by whoever sent the invitation; a cut inside a character or a NUL is refused
  by PostgreSQL, and one refused event kept its calendar from ever storing a
  cursor again. An id is looked up by the spelling it was stored under, and the
  notes hold what Google allows, because an edit writes them back whole.
- **A create sent to Google or Microsoft is not repeated after a lost connection
  or a server error**: the first one may have landed, with its invitations. Only
  an answer that says it was not processed (429, 503, a rate limit) is tried
  again.
- Keep IMAP credentials, OAuth tokens and two-factor secrets encrypted with
  `ROLLTOP_MASTER_KEY`.
- **The compose editor renders line breaks that are not in the markup, so the
  outgoing HTML has to be given them** (`convertTextNewlinesToBreaks`, called
  from `prepareComposeHTML` for both the send and the draft). `.compose-editor`
  is `white-space: pre-wrap`, and a browser pasting plain text into such an
  element inserts the newlines as text rather than as `<br>`: the writer sees
  their paragraphs, and every mail client renders the same body -- whose HTML
  part is read with the CSS default -- as one run-on block with the signature
  folded onto the last sentence. The conversion runs over text nodes on the way
  out and skips `pre`, `.rolltop-reply-body` and `.rolltop-forwarded-body`,
  because the newlines inside quoted and forwarded markup came from the
  original message's source and were never breaks. Removing the `pre-wrap` rule
  instead would fix new pastes and silently flatten every draft already saved
  with bare newlines in it.
- **The text part of a composed message is read off the same markup the HTML
  part is, never off `innerText`** (`composeTextFromHTML`). `innerText` counts a
  line twice wherever the browser left a `<br>` at the end of a block: the empty
  line between two typed paragraphs is one `<div><br></div>`, renders as one
  blank line, and came out of `innerText` as two -- so the reader who sees only
  the text part, which is the reader who has no HTML part to fall back on, got
  the message spaced out twice as far as it was written. What matches the
  rendering is that a block ends the line it is on, a cell ends a column, and a
  `<br>` ends a line wherever it stands -- one at the end of a block adds
  nothing on top of the block's own ending, while one that ends a bold run
  still breaks the line that run is on. Inside a quoted or forwarded block the
  whitespace is read the way the client that rendered the original read it,
  runs of it as one space, for the same reason `convertTextNewlinesToBreaks`
  leaves those blocks alone: otherwise a reply to any mail whose source is
  indented one tag per line went out as a text part of empty quote markers with
  a word adrift in each. The quoted message of a reply is a `<blockquote>`
  there and gets its `>` markers back on the way out, because the text part has
  no other way to say what the writer did not write.
- Keep tests for tenant isolation current when changing sync, search, message, attachment, blob, or route behavior.
- Keep sync incremental: fetch by UID after each mailbox's last stored UID, stream messages into storage, and update `sync_runs` progress during long runs.
- An account's `auth_type` decides how it authenticates. A `google_oauth`
  account stores no password at all; do not add a fallback that reads one.
- **Whether an IMAP connection is encrypted is asked of the socket, never of
  the go-imap client** (`imapclient.transportEncrypted`). `client.New` leaves
  its own `IsTLS` false for every connection the caller dialed, and this package
  dials its own so it can wrap the socket for the fetch watchdog -- so the
  cleartext gate that guards an XOAUTH2 token read `false` on a finished TLS
  handshake and refused every Google account with "refusing to send an OAuth
  access token over an unencrypted connection". The gate itself is right and
  stays: a bearer token is as good as the password it replaced. Only its input
  was wrong. The socket is what was negotiated; `UseTLS` is only what was
  intended. Anything wrapping the socket must stay unwrappable here, or the
  gate silently starts refusing again.
- Gmail's label views (All Mail, Important, Starred) must stay excluded from
  sync by default. The data model stores one folder per message, so mirroring
  them duplicates most of the mailbox.
- **A category is defined in exactly one place** (`mailparse.categoryDefinitions`)
  and nowhere else: the name is the stored value, the view name, and the URL
  segment at once, so the sidebar, the router, validation, and the API payload
  all derive from that list. Do not add a second list of categories anywhere,
  and do not rename a name without a migration -- it is in the database and in
  people's links.
- **Only `Invoices & Contracts` reads message content, and only out of machine
  mail.** Every other category is a header claim the reader could check
  themselves; that one cannot be, because an invoice and a delivery notice are
  the same robot as far as headers go. So it is decided in a second step
  (`applyInvoiceEvidence`), it may take mail out of `Notifications` and
  `Newsletters` only, and it must never take mail the headers called a person
  writing: wrongly filing somebody's mail into a paperwork list costs more than
  leaving one invoice among the notifications. The two evidence grades exist for
  the same reason -- broadcast mail will put "Rechnung" in a subject line, so it
  needs a document, not a word.
- **A parcel is not a category, and a tracking number needs evidence.** Delivery
  extraction (`mailparse.ExtractDeliveryNotices`) produces rows in `shipments`,
  not an answer on the message, because one parcel is talked about by four
  messages and one message can name a parcel per item of an order. It reads the
  same `CategoryContent` classification does and runs in the same pass, so the
  fetch path pays for one reduction and not two. A number is only taken when
  something says what it is -- a carrier's own tracking link, a label beside it,
  or a shape only one carrier issues -- because an order number, an invoice
  number and a phone number are all digits; do not relax that to a bare number
  match. The sender is a hint for *whose* number it is and never a gate on
  whether to look: the earliest notice of a parcel is the shop's dispatch mail,
  not the carrier's.
- **A parcel list vouches for what is on it, so spam names no parcel.** "Your
  parcel could not be delivered" is the commonest phishing lure there is, and a
  fake notice listed beside the real parcels looks like one of them. Three gates
  keep it off, and all three stay. A message the receiving server marked as spam
  (`mailparse.SpamVerdict`: only a *yes* is read, so a forged header can take
  mail out but never vouch for it) yields nothing. A message that signs as a
  carrier's team yields nothing unless that carrier sent it or it carries that
  carrier's own tracking link with a number (`impersonatesCarrier`; another
  carrier's link exempts nothing). A subject line that calls the parcel "Ihre
  DHL Sendung" is weaker evidence, because shops and the services they hire
  write exactly that behind their own click tracker: it is believed when the
  message's links vouch for its sender (`linksVouchForSender`) -- at least one
  leads to the sender's registered site (public suffix list) or to a
  shipping-notification service (`shippingNotifierHosts`), and none leads to an
  anonymous host, a short link, an IP address or a domain dressed up as a
  carrier. Only links count, never an image's `src`, because shops host their
  pictures where phishing pages live; keep generic newsletter click trackers off
  the notifier list for the same reason. The backfill reads links as far into
  the markup as the fetch path does, or a version bump would take back a parcel
  the fetch path accepted. And
  a message in a Junk folder counts as no evidence in any shipment read, so
  Report spam takes the parcel off the list without waiting for a re-read.
- **The reader outranks the classifier here too.** `shipments.manual_status`
  holds what the reader said about a parcel, beside what the mail said rather
  than over it: a parcel that arrived without the carrier ever reporting it, and
  a number that was never a parcel, are the two states extraction can never
  reach on its own. Everything that groups, counts or hides a parcel reads
  `Shipment.EffectiveStatus()`, never `status` directly, and the extracted
  column keeps being updated underneath so taking a correction back returns the
  carrier's answer instead of a stale one. This is the same shape as
  `category_sender_overrides`, for the same reason.
- **A later message wins, an earlier one does not.** `shipments.reported_at`
  holds the date of the message the stored day and status came from, and
  `ReplaceMessageShipments` only overwrites from a message at least as recent.
  The backfill reads newest-first by design, so without that rule last week's
  "on its way" would undo this morning's "delivered". `store.DeliveryVersion` is
  the generation bump for changed rules, on the `CategoryVersion` model; the
  backfill only ever reaches what blob retention still holds, which is why
  extraction has to happen at fetch time.
- **A ticket is not a category either, and it needs evidence too.** Ticket
  extraction (`mailparse.ExtractTravelBookings`) produces trips in `trips`, with
  their legs in `trip_segments` and the messages behind them in
  `trip_messages`, on the parcel shape and for the parcel reason: the booking,
  the ticket and the seat reservation are three messages about one journey. Six
  sources count and nothing else does: schema.org reservations in the HTML
  (`travel_schema.go` -- reservations only, never a bare `Event`, which is an
  advertisement), a shop's Google Calendar / Outlook.com add-to-calendar link
  (`travel_links.go`, EVENTIM's "Im Kalender speichern") -- read only beside
  ticket words **and** an order or booking number, because a newsletter puts
  the same link under an event it advertises and never an order number; a link
  that would have to be fetched (an .ics download) is never followed, a UTC
  instant takes the local wall clock the same mail writes for it
  (`writtenWallClock`), and a zoneless copy of an instant another link states
  is dropped --, an Apple Wallet pass (`travel_pkpass.go`), Deutsche Bahn's
  itinerary table in its ticket PDF (`travel_db.go`, read from layout text and
  only from a document that is DB's), and a calendar object (`travel_ics.go`): from
  DB's own domains it is the journey and is read as train legs whatever its
  iTIP method -- one event per journey, each train read from the description
  (`dbICSLegs`, against real exports in `mailparse/testdata`), zoneless times
  as Berlin's -- so it joins the PDF's legs instead of standing beside them.
  A vehicle leg's identity is its departure minute (`TravelSegment.Key`, which
  `sameTravelLeg` and the stored `segment_key` share): the sources do not spell
  a regional train alike ("RE 74824", "RE15 (74824)"); from anyone
  else only a published object in a mail that calls itself a ticket, never an
  invitation, which the calendar card answers. The sixth is the fixed
  plain-text layout of a booking system this build knows (`travel_shops.go`):
  Reservix's order confirmation, read only from Reservix's own domains and
  only for an event line with a priced admission under it beside an order
  number, and atavolo's reservation confirmation ("Datum:", "Uhrzeit:"), read
  only from mail atavolo signed or linked its own calendar entry in, because it
  is sent from the venue's address. A layout reader is a template of one
  system, recognised by that system's own mark -- the DB rule, not a reader of
  ticket words -- and a new one comes with the same gate. A message with a trip shows the
  trip card **instead of** the calendar card, or one train is offered twice. A
  leg keeps its calendar object's UID (`trip_segments.ical_uid`) and reads as
  added when the reader's calendar holds an event with that iCalUID -- Gmail
  imports a DB booking's .ics into Google Calendar by itself. Do not add a reader that guesses a journey from words.
  A time without a stated offset is a floating time unless the source names its
  zone: a flight's airport (`airportZones`, where a miss stays floating) or DB's
  own timetable clock; never assume the reader's or the server's zone.
- **A later ticket mail updates a leg, a silent one never removes it.**
  `ReplaceMessageTrips` upserts legs by `segment_key` and only overwrites a field
  from a message at least as recent (`reported_at`); a check-in mail naming the
  outbound flight says nothing about the return, and that silence is not a
  cancellation. Every leg records the messages that named it
  (`trip_segment_messages`): a leg is drawn only while one does, and re-reading
  a message drops the legs that message alone named and no longer names
  (`dropUnnamedSegments`, carrying a calendar link to the leg at the same
  departure) -- without that, every `TravelVersion` bump that respells a leg
  leaves the old one standing beside the new. A seat reservation with no ticket (`seat_only`) is folded into
  the ticketed leg of the same train on the same day **at read time**
  (`foldSeatReservations`), because the two arrive in either order and from
  different bookings. Adding a journey to the calendar is the event dialog's
  Save, seeded by `journeyPrefill` with the way there and back as travel time,
  never a write of its own; the created event is recorded on the legs
  (`calendar_event_id`, a pointer joined at read time, so a deleted event reads
  as not added). Only a trip the **fetch path** created, from a message sent in
  the last few days, for a journey still to come is pushed (`trips.notify_at`,
  `webpush_trips.go`): the backfill and an initial sync go through the same
  store call with `notify` false or with old mail, and must never announce the
  tickets a mailbox already held. `store.TravelVersion` is the re-read bump.
- **Changing what a category means is a `store.CategoryVersion` bump, not a
  column reset.** The backfill re-reads mail an older generation filed, a batch
  at a time, while the rows keep the category they already have; emptying
  `messages.category` to force the same pass would blank every category list for
  as long as it runs.
- **A re-pass may only improve an answer, never guess at one that exists.** Every
  fallback in classification -- the sender address, a scan that stopped at
  `maxCategoryScanBytes` -- knows less than the headers and the whole-message
  parse that filed the row in the first place, so it may fill an empty category
  and must never replace a filled one (`CategoryCandidate.Category`,
  `CategorizeReaderScan`). This is not a nicety: blob retention prunes raw
  messages after `ROLLTOP_BLOB_RETENTION` (14 days by default) and clears
  `blob_path` with them, so a pass that re-decided unreadable rows from their
  address would drain most of a mailbox into the default list. Those rows are
  not selected at all. A message that has *never* been classified is the
  opposite case and must always leave a pass with something, or it is selected
  forever.
- The whole-account lists - All Mail, Inbox, and every category view - read one
  flag, `mailboxes.show_in_all_mail`, through `Store.inPlayMailScope`. Sent,
  Drafts, Trash and Junk default it off (`defaultMailboxShowInAllMail`), and that
  default has exactly one definition: do not restate the role list in SQL. It is
  a default, not a rule - a reader may switch any of them back on, so a backfill
  that changes it belongs in a versioned migration's statements and never in a
  migration's `After` step, which runs again on every startup and would overwrite
  that choice. Junk is the one folder the lists drop by role regardless, because
  Report spam promises the message is gone from them.
- **The provider's own copy of mail this Rolltop sent is out of those lists too,
  and the folder cannot be what says so.** Keeping Sent out of them is a
  property of the folder, and Gmail's All Mail is one folder holding what
  arrived and what was sent -- so a reader who mirrors it (against the default,
  but it is their switch) saw every reply and every filter forward come back as
  mail waiting on them. The message answers it instead: every send records the
  Message-ID it is about to use for the account it sends from
  (`Store.RecordOutgoingMessageID`, before the send -- the provider can file its
  copy the moment it accepts the message), `CreateMessage` resolves that once
  into `messages.own_outgoing_copy`, and `inPlayMailScope` drops those rows.
  Five properties keep it from hiding real mail, and each of them is a way it
  did. The test is what **this installation sent**, never "mail from my own
  address": a printer, an alarm system or a spoof can send as the reader. The
  ledger is keyed by the **account the mail leaves through** -- the identity's,
  which `forwardIdentity`'s fallback pass can put on a different account from
  the forwarded message's -- so the same message delivered to another account of
  theirs is mail that account really received and stays visible. **Sent and
  Inbox are exempt**: a reader who puts Sent back into these lists is asking for
  exactly this mail, and a copy the server delivered into the Inbox is mail that
  arrived however it was sent -- a note to oneself and a Bcc to one's own
  address are indistinguishable from the All Mail copy by Message-ID alone.
  Detection may neither hide a copy behind one of these rows nor hide one of
  them behind a copy (`duplicateCopyShowsInLists`): two accounts of one reader
  both mirroring All Mail put the sender's copy and the delivery in one group,
  and the older row winning took the delivery out of every list. And the ledger
  rows are **kept, not expired**: a folder whose UIDVALIDITY resets is
  re-imported from scratch years later, and a window that had closed by then
  would put every older send back into the lists. Rows stay in their own
  folder's list throughout -- keeping mail out of the combined lists is not
  hiding it.
- A conversation row is the message its list selected - the seed the list query
  returned - and `conversationView.ListDate` is that message's date. Threads are
  hydrated in full, so a row's thread carries messages the list excludes; taking
  one of those as the row prints a date the row is not sorted by, and the date
  section headings group on exactly that date. Thread-wide answers (message
  count, participants, read state, starred, attachments) still come from the
  whole thread.
- **Pressing Delete is the whole decision.** Filing mail is decoupled from the
  IMAP work behind it, and the row is gone from the reader's lists whatever that
  work does. Two things hold it off screen and they answer different questions.
  A list's own dismissal (`MessageList`'s `dismissedIDs`) covers the rows that
  list is holding, for as long as it holds them. The **filing**
  (`lib/filedMessages.ts`) is the durable half, and it exists because everything
  else that draws a row went straight past the dismissal: a page cached in
  memory or in `localStorage`, a prefetched neighbour, a remount after a route
  change, a reload finishing after the move. Deleted mail came back onto the
  screen seconds later, and pressing Delete on such a row asked the server to
  move a message it no longer had - the "could not be deleted" that followed.
  Every path that files mail records one - the list's `fileMessages`, the
  message view's, the drag/drop `moveMessages` in `App` - and
  `api.forgetMessages` takes the rows out of the cached pages at the same time
  so the stale copy cannot outlive the record. Four properties keep a filing
  from hiding real mail, and all four must stay.
  - A record is **self-releasing**. It names the folder the message left and the
    folder it is going to, and hides the row only while the row still claims the
    folder it left; any list that draws the row anywhere else drops the record on
    sight (`filterFiledConversations`), which is why nothing has to be cleared
    when a move lands. A rule of "hidden until it reaches Trash" alone went on
    hiding a message that had since come back: filed out of the Inbox, arrived in
    Trash, dragged back, and the record re-armed. A caller that cannot name a
    source folder - a drag holds the folder it dropped on, a header move covers a
    whole conversation - files on the destination alone and gets the weaker rule.
  - Records **expire** (`filedMessageTTLMS`) and the set is **bounded**, so a
    filing whose move never happened is a row the reader gets back eventually,
    whatever went wrong in the background.
  - Writes **merge with what is stored**. Two tabs are two copies of the map, and
    a plain overwrite meant the second tab to file anything dropped the first
    tab's filings - mail one tab deleted was drawn again after a reload. Tabs
    also follow each other through the `storage` event.
  - A filing is filed **per account**, against that account's own destination.
    Every path that can span accounts splits by `conversationAccountMessageIDs`
    first: a record naming another account's Trash never stops hiding the row,
    because the copy arrives in its own. The queued-move watch may keep the
    coarser grouping - it only ever gives rows back - but filing may not.

  A message Rolltop itself answers for with "no such message" is filed with no
  destination at all, which hides it everywhere - that is the stale row that
  could be neither opened nor deleted. Only Rolltop may say that: the answer
  carries `code: "message_gone"` (`writeMessageGone`), because Go's own
  `http.NotFound` and every proxy in front of the app answer 404 in plain text,
  and a client acting on the status alone would hide a message that is still
  there because a gateway answered for it.
- **Only three things put a filed row back, and a failure is not one of them.**
  An undo, a move that was never dispatched, and the reader asking for it. A
  move the server *refused* leaves the row filed and says so
  (`reportFilingFailure`), with "Show again" on the toast: the reader pressed
  Delete, and a row that reappears on its own is the thing they reported as mail
  coming back from the dead. What is handed back without asking is the mail
  nobody was asked about - the chunks a background commit's keepalive budget
  never sent and the messages behind one the connection failed for
  (`executeMailboxMove`'s `skippedIDs`), which never left the
  browser, and a drag/drop the server refused - nobody asked for those rows to
  be out of the way, they were asked to be somewhere else and are not there.
  Never release a dismissal or a filing because the request finished or a run
  completed: a queued move ends minutes later, and the rows return to the screen
  for the gap until the reload answers, which is the flash this whole path
  exists to prevent.
- **Leaving the app must not turn a delete into a failure.** Hiding the page is
  what commits every action still inside its undo window, and on a phone it is
  also what cuts the connection, so the requests sent there are the ones whose
  answer never arrives. These keep that from coming back as a stack of red bars,
  and as mail that was never deleted:
  - A move, of messages or of a whole filter, runs under `moveRequestContext`
    and not under the request: a dropped connection used to cancel it while it
    waited its turn. Once its client is gone it ends with the server's lifetime,
    so it cannot hold a shutdown, and a move that ran out of time is logged
    (`moveError`) because nobody may be left to be told.
  - The browser sends a request it could not deliver again (`lib/deliver.ts`),
    once the reader is back. Attempts the app was in the background for do not
    count, those made on screen are bounded, and one made on screen while the
    browser knows it is offline fails at once. This is a retry held in memory and
    not a queue: it is not kept across a reload, and reloading for a new build
    waits for it and is dropped when the reader has started something
    (`whenSafeToReload`). It is only for requests that mean the same thing twice
    (move, read state, snooze), never for a copy, a send or emptying the Trash.
  - A repeat names the decision it repeats (`X-Rolltop-Request`) and gets the
    answer the first request got (`answerOnce`), waiting for it if that one is
    still working. Without it the repeat of a large move queued behind its own
    first run and was refused, and a read mark sent again in the evening undid
    what the reader had done since. Only successes are remembered, per user, in
    memory. A whole-filter move sent again is also held to the moment it was
    decided, because the server resolves the filter when the request arrives.
  - The moves one commit hands over travel joined per destination
    (`createMoveBatcher`), sent in a microtask so they leave before the page is
    frozen, and never more than the server moves inline
    (`inlineMoveMessageLimit`): past that they would be one background run, and
    one bad message would fail the run for its neighbours. A refusal that may be
    about a message is asked about separately; any other is every caller's.
  - A background commit does not count as the list being busy, a request that
    lands late does not navigate a reader who has gone on, and failures that
    share a reason share one toast that waits for the reader to see it
    (`lib/filingFailures.ts`). The queued-move watch spends its limit only while
    it is watching, never on time the page was suspended.
- **A move of a message the server no longer has is done, not failed.**
  `apiBulkMoveMessages` has answered ids that resolve to nothing with
  `ok, moved: 0` for a while, and `apiMoveMessage` - the path a single delete
  takes - now agrees with it. A 404 there became "Delete failed: Not Found",
  which put the row back and left the reader with a row no further attempt could
  ever remove, because every attempt asked the same question about the same
  missing message. The client must **not** read the status for this: the same
  route answers 404 for a destination folder it cannot resolve, and so does
  anything in front of the app, and treating those as moved files mail away on a
  request that never touched it. The route says what happened; the status does
  not.
- Whatever proves a move also takes the rows out of the list's own data
  (`onMessagesMoved`) rather than leaving that to the reload - and only what
  proves it may: a queued move has been accepted, not performed, so reporting
  its rows moved takes them out of the list the dismissal is measured against,
  and the next reload hands them back with nothing hiding them. Read outcomes
  per message and per run, never per batch: a move that relocated part of a
  thread settles exactly the messages it took, and a set of runs that did not
  all end the same way settles each run's own messages, or one refusal decides
  the fate of mail it never touched.
- A conversation row can span accounts, and filing it means filing all of it. A
  thread carries copies of the same mail whenever several of the accounts were
  addressed, or none of them was - Bcc, a mailing list - which is exactly when
  duplicate detection refuses to hide one behind another. Delete, Archive and
  Report spam name a role, not a folder, and every account has its own folder
  for that role, so such a row is split by account and moved once per account;
  the server refuses a move into another account's folder, so never send one set
  of IDs to one mailbox. Refusing the row instead - the old "conversation
  containing messages from multiple accounts" error - leaves mail the reader
  deleted sitting in another account. The row says which account each of its
  messages is in: `conversationView.MessageAccountIDs` is parallel to
  `MessageIDs`, not the distinct set of accounts, and the two are built together
  so nothing can shift them out of step. Each destination reports on its own,
  the way per-run outcomes already do above. Split filing brings two traps the
  single-folder version never had. A dismissal may cover only the messages that
  are really going: a row whose own account's copy is already in the
  destination, or was skipped for any other reason, stays on the list that holds
  it, and hiding it there hides it for good, because a dismissal lapses only
  when the list stops returning the message and this list never will. And
  "already there" is answered per account for the same reason - the row's
  mailbox speaks for its own copy alone, so it drops that copy from the move
  instead of refusing the whole row, and a row is refused only when no account
  has anything left to move. Every gate that greys out one of these actions
  (`rowSpamState` and anything added beside it) has to answer the same question
  the action does, or the button refuses what the swipe beside it would do. The
  keepalive request budget is the page's, not each move's: destinations share
  `keepaliveMoveChunkBudget` through `keepaliveChunkBudgets`, which hands the
  ones past it nothing rather than a rounded-up share, because a truncated
  background commit must under-claim rather than over-send.
- A mailbox's `sync_start_at` belongs in the IMAP search, not in a filter after
  the fetch. Apply it only to searches that decide what to **download** — the
  body fetches and `MailboxUIDSnapshot.FetchableUIDs`, which repair uses to pick
  missing UIDs. Never apply it to the searches that decide what to **delete or
  flag**: reconciliation deletes local messages absent from the server's UID
  list, and read/star sync marks every local message outside the returned set as
  unread or unstarred, so a cutoff-limited list there destroys mail that was
  mirrored before the cutoff existed.
- **Reconciliation is never switched off, only paced.** It is the one thing that
  removes local mail the server no longer has, it has exactly two callers — the
  sync turn and emptying Trash — and nothing anywhere retries what it skips. So
  a folder that stops being reconciled keeps every message deleted elsewhere,
  permanently, while still receiving new mail: the mirror silently stops being a
  mirror. It used to sit behind `shouldSyncInlineMetadata` together with the flag
  sync, which meant exactly that for every folder over `inlineMetadataSyncLimit`.
  Those two belong apart. The size limit is about the flag sync, which searches
  the whole folder twice and then writes a flag for every local message outside
  each answer; a skipped flag sync leaves a read mark stale, which is recoverable
  and invisible. Reconciliation is one `UID SEARCH`, and a large folder pays for
  it on `largeMailboxReconcileInterval` rather than every poll
  (`mailboxReconcileDue`) — a pace, never a gate. Anything that would skip it
  must say so in a log line naming the folder and the reason, and must arrange
  for it to happen later. The one silent skip left is the store's
  `UIDVALIDITY` mismatch guard, which is deliberate: a folder whose generation
  moved is not one to delete from.
- Reconciliation reads every row the folder holds, so it reads them **narrow**.
  `ExpungedMessage` exists for that: it carries the id, UID and blob locator the
  callers act on and nothing else. Selecting whole `MessageRecord`s there pulled
  every body and HTML part of a fifty-thousand-message folder into memory to
  answer a question about UIDs.
- Google is the leading system for the contacts it owns. A local write to a
  contact whose `source` is `google` must reach Google before the local row
  changes, or the next sync silently undoes it. On an etag conflict, adopt
  Google's version and say so; never force the local one through.
- An email address identifies at most one contact where something has to resolve
  it to one -- the Me contact, a reply identity, an import's merge target, the
  picture beside a sender -- but the address book may hold it more than once.
  Google lets two people share an address, so a unique index over it made the
  second of them unstorable and failed the whole sync rather than one row. One
  contact still carries an address once; saving dedupes by normalized address,
  because two rows for one address are two answers to a question that has one.
- **A reply is sent from the account that received the message**
  (`replyFromIdentityID` asks `receivingAccountIdentityID` first). The identity
  is chosen by `messages.account_id`, the IMAP account the message arrived
  through, and only among that account's identities does the address the
  message was sent to pick the alias. The headers alone cannot answer this: mail
  that arrived through a list, an alias the address book does not carry, a Bcc,
  or a forward from the reader's other account names no address of this account
  in To/Cc -- or names one of a different account -- and matching them sent the
  reply out through a server the message never touched. Header matching remains
  the fallback for a message whose account has no identity at all.
- An outgoing identity is created by hand and never derived. It comes from the
  identity editor, from adding a mailbox, or from provisioning a user (sign-up,
  OIDC) -- `Store.EnsureMailIdentityForEmail` is the only door, and every caller
  is an act where the user named the address. Editing an existing mailbox is not
  one of them: it would hand back an identity the user removed. Nothing else may
  add one. Deriving them from the Me contact's addresses -- which is what
  `SyncMailIdentitiesForMeContacts` used to do -- let the address book decide
  what the From menu offered, so every address a Google sync or a vCard import
  put on the reader's own card became a sending identity they never chose. The
  sync now only re-binds and renames the rows that exist.
- An identity is removed by the user, or by the schema, and by nothing else.
  `mail_identities` cascades on its `contact_emails` row, so deleting the
  address an identity sends from takes the identity with it; that is the only
  removal the code does not ask for. The sync must not delete the rows it cannot
  match -- clearing `is_me` on a contact would then destroy every identity
  behind it, signature and server choices included.
- An identity points at a `contact_emails` row and cascades on its deletion, so
  saving a contact must not give its addresses new ids. `replaceContactEmails`
  matches them by normalized address and updates in place for exactly that
  reason -- and records the submitted order in `sort_order`, which the ids used
  to carry by accident; the other detail lists have no dependents and are still
  rewritten wholesale. `SyncMailIdentitiesForMeContacts` re-binds an identity by
  the address it stores as a second line of defence, but only when no Me address
  claims it by id: doing it for any unclaimed address would let a second Me card
  carrying the same address steal the first card's identity, and deleting that
  card would then cascade the identity away.
- Which holder answers for a shared address is decided in exactly one place,
  `contactEmailOwnerOrder`: the reader's own contact, then whoever carries it as
  their primary address, then the oldest. Resolve with
  `GetContactByEmailForUser` or the first holder from
  `ListContactEmailHoldersForUser`; never with a bare `LIMIT 1`. Anything that
  has to pick between the holders walks that list, and two of them invert part
  of the order for stated reasons: a Google-owned row is never adopted as the Me
  contact or as a local write's target, and the sync ranks the Me card last when
  choosing which local contact a Google person is, so the reader's own contact
  cannot become the mirror of somebody they share an address with.
- Provenance on a contact — `source`, `google_connection_id`, `external_id`,
  `etag` — is written only by the sync and the write-back path.
  `UpdateContact` deliberately leaves those columns alone so an ordinary edit
  cannot detach a contact from the account that owns it.
- Disconnecting a Google account demotes its contacts to local ones. Do not
  make it delete them: the user asked to stop syncing, and Rolltop's copy is
  often the only one they can still reach.
- Google is the leading system for calendars as well, and by the same rule: a
  create, edit, deletion or invitation answer reaches Google before the local
  row changes, and an etag conflict is resolved by adopting Google's version.
  Disconnecting an account does delete its calendars, unlike its contacts — a
  calendar is a pure mirror with no local editor behind it, and one left behind
  could never sync, never be edited and never be switched off again.
- An all-day event has no instant. Its bounds are stored as midnight **UTC** of
  the plain dates Google named, and everything that formats or compares one has
  to read it in UTC. Anchoring it to the viewer's zone moves a public holiday
  onto the wrong day for anyone west of that zone.
- The Calendar sync window lives inside Google's sync token. A request carrying
  a `syncToken` must not also carry `timeMin`; keep every other parameter
  (`singleEvents`, `showDeleted`) identical between the initial read and its
  deltas, or the deltas are undefined.
- A calendar the user has switched off is not synced. Switching one on triggers
  its own first sync, because an unsynced week renders as an empty one and reads
  as "nothing scheduled".
- **A calendar the reader hid is out of the calendar view entirely, and hiding
  is what says so -- not a second gate.** `calendars.listed` (Settings ->
  Preferences -> Calendars) decides which calendars the calendar's Calendars menu lists, and
  the second-calendar choice and a new event's calendar are offered only among
  those. `Store.SetCalendarListed` switches a hidden calendar off and takes the
  second-calendar mark off it in the same write, and the API refuses to give
  either back while it is hidden, so `selected` keeps meaning "drawn and synced"
  and the sync loops and the range query need not ask about the listing. The
  store enforces both refusals itself (`ErrCalendarHidden`), so a hide racing
  a switch-on from another tab cannot leave a hidden calendar drawn, and the
  create route refuses a hidden calendar too: it is no longer synced, so an
  event created there would exist at the provider and never appear in the
  week. Showing it again lists it switched off. Every calendar an upgrade finds stays
  listed: hiding is the reader's choice.
- **The day lens changes how the week is drawn, never what it holds.** It is
  how the week is always drawn -- there is no switch for it any more: one day
  opens up with a lane per calendar and every other day is sized by how much it
  has at once (`dayColumnWeights`). Clicking the open day's name closes it,
  which leaves the days sized by their load with no lanes; clicking any other
  day opens it there. A week with nothing timed in it opens no day on its own
  (`resolveLensIndex`), rather than widening Monday around an empty column. The widths are one custom property, `--calendar-day-columns`, set on
  `.calendar-main` and read by the day names, the all-day bar and the grid
  alike -- set it on one of them only and the columns stop lining up. The
  grid is the one row that scrolls, so all three reserve its scrollbar
  (`scrollbar-gutter: stable`, which needs a non-visible overflow to apply):
  without that the grid's columns are a scrollbar narrower than the ones
  above them and every edge drifts further left towards Sunday. Lanes
  follow `calendarAccountGroups`, the one order the Calendars menu and the calendar
  settings use, and a calendar the order does not know still gets a lane
  (`lensLaneCalendarIDs`): drawing an event in an unnamed lane is recoverable,
  dropping it is not.
- **A phone draws the calendar as a day, three days, an agenda or a list --
  never the seven columns.** Below the app's phone breakpoint
  (`compactCalendarQuery`, the 760px the sidebar collapses at) the week's
  seven columns leave each day a sliver, so `CalendarView` draws one of four
  views instead (`mobileModel.ts` for the arithmetic, `MobileCalendarViews.tsx`
  for the parts only a phone draws); the desktop week is untouched. The day and
  three-day views are **the week's own grid over fewer days** -- the same
  `--calendar-day-columns`, `layoutDayEvents` and drag code -- so a fix to the
  grid reaches them without a second copy; the three-day view sizes the tapped
  day wide (`threeDayColumns`) and draws no lens. The agenda and the week list
  draw no grid. The route names a **day** on a phone (`calendarDayURL`): the
  desktop reads the week it falls in, so the same address works on both.
  Whatever the view shows, the load is **whole weeks** (`calendarLoadRange`),
  the shape the offline store keeps -- a range starting mid-week would fall
  back to a saved copy only by accident. Three rules keep the views honest.
  A timed event that fills a day (`timedEventFillsDay`, twelve hours of it,
  measured per day) is drawn with that day's all-day events, because an
  absence entered as 00:00-00:00 is a column-high bar that takes half the
  day's width from the appointments beside it -- and such a chip is **not
  draggable**, since an all-day drag moves by whole dates and would turn it
  into an all-day event. A phone shows and hides calendars with chips under
  the head in every view (`MobileCalendarChips`) and draws no Calendars menu:
  the chips are that menu's own switches laid flat (`toggleCalendar`, i.e.
  `selected`), never a filter of their own, so the two cannot disagree, and
  their last chip leads to the calendar settings, where the listing and the
  second and busy calendar are chosen (`CalendarRoleChoices`, shared with the
  desktop menu so both places write the roles the same way). And the agenda's free time counts the
  journey as taken, as the week's layout does, and names only gaps between
  appointments: it does not know the reader's working hours. On a phone the
  calendar **is** the page: it fills the screen under the top bar and only its
  grid or list scrolls (`.content:has(> .calendar-shell > .calendar-main.compact)`),
  because a grid with a height of its own inside a page that also scrolls
  carried the header and the date away before the day moved. Its head is two
  rows and the day view's date lives in the header's date button alone; every
  line added up there is a line of the day the reader cannot see.
- **A drag in the week is the dialog's Save, not a write of its own.**
  Moving, copying (Ctrl, or Option on a Mac) and pulling an event's end
  (`useWeekDrag`, `weekModel`'s drag arithmetic) restate the event exactly as
  the dialog would submit it at the new bounds and send no copy field, so linked
  copies follow and an unchanged guest list stays unsent. Only what
  `eventEditable` lets the dialog save may be dragged -- one rule for both, or a
  block moves that its dialog would refuse. A copy of an event with guests or an
  online meeting is **never** created on the drop: it opens as a new event,
  because creating it would send invitations or book a meeting from a flick of
  the wrist. What moves is the distance travelled, snapped to the quarter hour,
  not the start snapped to the grid, and all-day events shift in UTC dates.
  Drawing a new event only opens the dialog. Touch is left to scrolling.
- **Duplicate is a new event the reader looks over, never a write of its own.**
  The event dialog's Duplicate (any provider, including a meeting somebody
  else organizes or an event in a read-only calendar, since the duplicate is
  the reader's own) opens a new event seeded by `copyPrefill` -- the one seed
  the copy drag uses too -- at the original's time with the date focused.
  Guests carry over without their answers, the original organizer becomes a
  guest and the reader the organizer, and an online meeting is asked for anew.
  Two properties keep it honest: nothing reaches the provider until Save, which
  is what makes carrying a guest list safe; and the original's join details
  are taken out of the notes (`withoutMeetingJoinDetails`), because the new
  meeting gets a link of its own and the old block would send its guests into
  the wrong call -- whether or not the original is an online meeting itself,
  since an Outlook invitation kept in a Google calendar and the second
  calendar's copy of a Teams meeting carry the block without being one. Placeholders, travel blocks and events still waiting in the
  offline outbox offer no Duplicate.
- **An event's context menu offers what its dialog would, and nothing else.**
  A right-click, a long press or the context-menu key on any drawn event opens
  `EventContextMenu` -- Open, Duplicate, joining its meeting, the invitation
  answer, the provider's own page, Delete or Discard. It is one delegated
  handler on `.calendar-shell` that finds the event by the `data-event-id`
  every drawn event carries, so a new place that draws events gets the menu by
  carrying the attribute, not by wiring a handler. The gates are the dialog's
  (`eventDuplicable`, `eventRemoval`, both in `weekModel`), and Delete asks
  the dialog's own question (`deleteQuestion`) before anything is sent --
  a menu item is one click from cancelling a meeting for every guest. A menu
  write has no form to keep a refusal in, so it reports in a toast and a
  refused delete redraws the week. Anywhere outside an event keeps the
  browser's own menu.
- **A mailed invitation is shown, and adding it is the dialog's Save.** A
  message carrying a calendar object -- an `.ics` attachment, or the
  `text/calendar` alternative Outlook and Exchange send instead, which never
  becomes an attachment row -- gets a card above its body
  (`MessageCalendarCard`, read from `/api/messages/:id/calendar`, parsed by
  `backend/icalendar`). Three properties keep it honest. Adding opens the
  event dialog seeded with the event and **without its guests**: they are the
  organizer's guests, and an event entered with them would invite every one of
  them again from the reader's account. The thread view only looks inside the
  message being read, and only in the local copy
  (`messageCarriesCalendar`); an attachment row answers for everything else,
  because asking IMAP for every drawn message to find out would cost a fetch
  per message. And "already in your calendar" is the provider's `iCalUID`
  matched against `calendar_events.ical_uid`, never a guess from title and
  time -- and only in a listed calendar: a hidden one keeps its rows but is no
  longer synced or drawn, so an event it holds may still be added.
- **An opened calendar file gets the message card, and is not kept.** The
  Android app offers itself for `.ics` files and hands them to `/calendar/file`
  (`CalendarFileView`) over the shared-file bridge; `POST /api/calendar/file`
  parses the body and answers with the payload a message's calendar has
  (`writeCalendarCard`), storing nothing. It draws `CalendarCard`, so adding is
  the dialog's Save without the guests there too. An answer by mail is never
  offered for a file: without the message there is no account it arrived
  through to answer from. An invitation a connected calendar holds is still
  answered there. The app does not come back to that page on its next start
  (`NativeSharePolicy.locationToRemember`), because the file is gone by then --
  and Android hands a recreated activity the intent it was first started with,
  so whether that was followed is kept in its saved state
  (`NavigationIntentPolicy`). The file itself is known by `android_share` in the
  address alone, so a signed-out reader's address is kept past the sign-in
  (`lib/signInLanding.ts`). A file may hold one VCALENDAR per event, and the
  cards read all of them (`icalendar.ParseFile`); `Parse` stays with the first,
  which is what the ticket reader's rules were written for. An opened file is
  read much further than a mail's (`ParseOpenedFile`, 500 events to 25), because
  a year of bin collections is there to be entered and not to be looked at.
- **A file of several events is added as a whole, and the server walks the
  list** (`calendar_import.go`, `CalendarImport`). A phone suspends the page the
  moment the reader leaves the app, so a list walked in the browser stood still
  there, or was lost when Android ended the app. The browser sends the list once,
  named by an id so that a start sent again finds the import it began
  (`deliverRequest`), and from then on only watches (`useCalendarImport`): a page
  may be left or reloaded at any time. Each reader has one import at a time. It
  ends when it is through, when the reader stops it, and after three refusals in
  a row; its outcome is kept until read, and shown in the calendar and on the
  file page once the file itself is gone (`CalendarImportNotice`). It lives in
  memory: one a restart ends is not taken up again, a page that watched it says
  so, and adding the file once more enters only what is missing. What was refused
  waits behind the rest on the next attempt, or three faulty events would end
  every one. A series whose first date was moved, cancelled or excluded
  (`FirstGone`) is left to the dialog, because that date is all an import could
  enter. With more than one calendar to write to, none is preselected: a hundred
  events in the wrong one come out one by one. Guests are left out as they are in
  the dialog, and so are the file's own reminders, since Rolltop writes none.
  An import enters nothing where that calendar already holds an event with the
  same title, place and time (`Store.SameCalendarEvent`). This is the one
  comparison by title and time there is, and it is no "already in your calendar":
  an entered event carries the provider's UID and not the file's, so nothing else
  tells a second import, or one resumed after an interruption, from the first.
  The card goes on asking the UID alone. The comparison is only as good as the
  mirror, so three things keep it true. Each import reads the calendar itself
  before its first event and then every minute (`readImportMirror`), whatever the
  last poll did: one switched off in the calendar view is never polled, and a
  Microsoft one is polled four months ahead only. While it cannot be read, its
  events are refused and not entered. No create is cut off between the provider
  and the mirror by a browser that leaves; a restart can do that, since nothing
  waits for the import, and that first read makes up for it. And the page warns
  of events that ended over a year ago, which the mirror drops.
- **An invitation is answered where the event lives.** When a connected
  calendar holds the event with the reader as a guest (`my_response` on the
  match), the card answers through `/api/calendar/events/:id/respond`, so the
  provider tells the organizer and the calendar shows the answer. Otherwise it
  mails an iTIP REPLY (`icalendar.BuildReply`, `apiMessageCalendarReply`) to
  the organizer: through `sendCompose`, so it leaves from the account the
  invitation arrived through (`replyFromIdentityID`), records its Message-ID
  and is kept in Sent like any send. Three properties keep it honest. A reply
  names **only the attendee answering** -- restating the guest list would
  speak for people who did not answer. It is offered only for `METHOD:REQUEST`
  that the reader did not organize themselves (`invitationAnswerable`), so a
  cancellation, a shared event or one's own invitation is never answered. And
  the request names the event by index **and** UID, so a page showing a stale
  message cannot answer an event it never showed.
- **The calendar list is a menu in the calendar header, not a column.**
  `CalendarPicker` holds the visibility switches, the second-calendar choice
  and the way to the calendar settings; the week takes the whole width beside
  the app's own folder sidebar, which the top bar already hides. Toggling a
  calendar leaves the menu open (switching three on is the ordinary use), and
  the closed button still shows a dot per calendar being drawn. A phone draws
  chips instead (see the phone rule above), so nothing the menu offers may live
  only in the menu: whatever it chooses beyond the switches has to be
  reachable from the calendar settings too.
- **An event kept in two calendars is two Google events and one appointment.**
  A reader picks one second calendar (`calendars.copy_target`, unique per user)
  and an event entered anywhere else can be copied into it
  (`backend/calendarlink/linked.go`; each provider stores the link its own way,
  `backend/googlecalendar/linked.go` and `linkPropertyID` in
  `backend/m365calendar`). Five properties keep that honest. The
  link lives **at the provider**, as a private extended property on both copies, and
  `calendar_events.link_key` only mirrors it on every sync -- so a resync, a
  reconnect or a rebuilt mirror finds the pair again, and nothing local can
  invent one. A pair is the key **and the start** (`ListCalendarEventCopies`,
  `linkedGroupKey`): Google hands an extended property down to every occurrence
  of a series, and a copy somebody moved at Google is no longer the same
  appointment, so it is drawn on its own and an edit to the other leaves it
  alone. Only the copy that was entered (`link_primary`) carries guests; the
  copy carries none and every write to it restates its own empty list, or each
  guest is invited twice. The week folds a pair into one entry
  (`foldLinkedEvents`) -- the entered copy while its calendar is on, otherwise
  the first visible one -- and names the rest in `also_in` even when their
  calendar is switched off; folding never hides an event whose pair it cannot
  find. Edits and deletes reach every copy, the acted-on event first and alone
  deciding the error; a copy Google refuses afterwards is a `LinkedProblem`
  reported beside a successful answer, never a reason to undo the event the
  reader asked for. Every single-event answer names its copies
  (`presentCalendarEvent`), because the dialog starts its "Also add to" box
  from `also_in` and an answer without it would have the next save delete the
  copy.
- **A calendar belongs to one provider, and a pair may span two.** Rows in
  `calendars` say `provider` (`google` or `microsoft`), carry the provider's own
  id in `remote_calendar_id`, and fill exactly one of `google_connection_id` and
  `microsoft_connection_id`; every per-connection query names the provider, so a
  Google connection 3 and a Microsoft connection 3 never read each other's
  calendars. The web layer never calls a provider directly: every write goes
  through `calendarlink.Router`, which asks the calendar which provider it is,
  so an event entered in Microsoft 365 can keep its copy in a Google second
  calendar and the other way round. The pair logic lives once, in
  `calendarlink`; a provider only writes and reads `LinkKey`/`LinkPrimary`.
  Shared outcomes (`calendarlink.ErrRemoteChanged` and its relatives) are what
  the pair logic and the routes test against; each provider's own error values
  unwrap to them (`calendarlink.Sentinel`) and keep their own wording, which is
  how a message names the provider that refused.
- **A copy is never an online meeting of its own.** `calendarlink.CopyFor` and
  the follow step of `UpdateGroup` keep the copy's own `OnlineMeeting`, exactly
  as they keep its empty guest list: a copy of a Teams meeting that asked for a
  meeting would create a second one nobody was invited to. The join details
  reach the copy in the notes, where Microsoft wrote them. Once an event is
  online it stays so -- Outlook ignores a later `isOnlineMeeting: false` -- so
  the write-back only ever asks to turn a meeting on, never off.
- **A busy calendar holds placeholders, and a placeholder never takes on
  content.** Beside the second calendar a reader may choose one busy calendar
  (`calendars.busy_target`, unique per user, never the same calendar as
  `copy_target` -- choosing one role takes the other off it). An event copied
  there is rendered by `calendarlink.MaskedCopyFor`: its time under the
  calendar's placeholder title (`busy_label`, `store.DefaultBusyLabel` when
  empty) and no notes, place, guests or meeting. It is a member of the same
  linked group, marked at the provider with the role `busy` beside `primary`
  and `copy`, and `calendar_events.link_masked` only mirrors that. The role is
  what keeps it empty: every edit re-renders a `link_masked` copy as a
  placeholder whatever its calendar's role is by then, because deciding it
  from the calendar would write the full event into a calendar the reader
  later stopped using as the busy one. An edit made *through* a placeholder
  moves the other copies' time and nothing else, and never adds a copy --
  there is nothing in it to copy. The week draws a placeholder only when no
  other copy of its event is visible. A placeholder is never deleted on its
  own while its event exists (`calendarEventDelete` refuses, the dialog offers
  no Delete): it leaves when the box on the event is unticked or the event is
  deleted, because a group delete started from it would cancel the event for
  its guests from a calendar that shows none of it. One whose event is gone
  has no copies left and deletes like any event.
- **Travel time is events of their own at the provider and part of the event
  in Rolltop** (`backend/calendarlink/travel.go`). The journey there and back
  is blocked as two real events in **every calendar the event is kept in** --
  its own, the second calendar's copy, the busy calendar's placeholder -- so
  the time reads as taken in every client that shows any of them, and the week
  draws them as a hatched extension of the entry it draws rather than as
  appointments (`foldLinkedEvents`, `layoutDayEvents`). The pair beside a
  placeholder says what the placeholder says and nothing more: its stand-in
  title and the time (`travelForMember`), because the busy calendar is the one
  other people read. Taking a copy away takes its pair with it. Four
  properties keep that honest. A block carries the event's link key under the
  role `travelBefore` or `travelAfter`, mirrored in
  `calendar_events.link_travel`, and belongs to the event it **touches** -- the
  journey there ends where the event starts, the journey back starts where it
  ends (`Store.ListCalendarEventTravel`): a key is handed down to every
  occurrence of a series and the journey back starts where a back-to-back
  occurrence would, so a block is never a member of a copy group and
  `ListCalendarEventCopies` leaves it out. An event that gets travel and has
  no key is given one in the same write, as the primary of a group of its own.
  Every write to the event carries the blocks: a drag sends no travel fields
  and the minutes it has follow it, a delete takes them along, and a block the
  provider refuses afterwards is a `LinkedProblem` with `Travel` set, never a
  reason to undo the event. A block nothing touches any more -- its event moved
  or deleted in another client -- is drawn on its own, hatched, and is never
  deleted by a sync: folding never hides what it cannot place, and nothing but
  the reader deletes an event at the provider. An edit through a placeholder
  moves the journey and never changes its minutes, and an all-day event has
  none.
- **Microsoft 365 is read in windows, not deltas.** Graph v1.0 has a delta
  cursor only for the primary calendar's view, and a delta cannot `$expand` the
  extended property the link lives in. So `m365calendar` reads the near window
  (a fortnight back, four months ahead) on every poll and the whole mirrored
  window (a year back, two years ahead) on `fullReadInterval`, with
  `calendars.full_read_at` pacing it. A window read can only conclude that an
  event is gone for rows it would have returned, so reconciliation is limited
  to rows that **start** inside the window and further than `edgeMargin` from
  its edges (`ListCalendarEventRefsStartingIn`): an all-day event is stored at
  midnight UTC while Graph decides overlap from its midnight in the zone it was
  entered in, and a row near the edge deleted for its absence would flicker out
  and back every poll. Rows that ended before the whole window are dropped on
  the full read only. Every read asks for UTC and for text bodies
  (`preferHeader`); an all-day event is placed on the nearest UTC midnight.
- **A Microsoft write sends only what it changed.** Graph merges a PATCH, so
  the notes travel only when they were edited (rewriting them turns an
  organizer's formatted agenda into the text it was read as), the guest list
  only when it changed (Graph mails every guest about it, and the current
  version is read first so a stale mirror cannot drop anybody invited since),
  and every write carries the etag as `If-Match`; a refusal adopts Microsoft's
  version exactly as Google's does. A meeting somebody else organizes is read
  only in the dialog -- only its organizer can change it -- and the invitee's
  part is the answer (`accept`, `tentativelyAccept`, `decline`, always with
  `sendResponse`). Microsoft has no per-app revocation for one user, so
  disconnecting deletes the connection and its calendars and tells the reader
  where to remove the grant.
- A cross-account duplicate copy is hidden behind a pointer to the row that stays
  visible, and that pointer is only safe while it resolves. Deletes clear it in a
  SQLite trigger rather than in Go, because reconciliation, folder purges, account
  deletion, and generation rebuilds all delete message rows through different
  paths and a stale pointer in any of them hides mail that has no visible twin.
  One Message-ID held by two accounts is one message - every copy carrying that
  header is a copy of the same mail, whether the second account fetched it or the
  sender addressed both - so a group resolves whenever some copy can stand in for
  the others, and the only question is which one stays. Recipients answer it when
  they can: an account named in `To` or `Cc` holds a delivery of its own, and one
  that named none merely fetched the mail. When no name decides it - Bcc, a
  mailing list, or several of the user's accounts named at once - placement
  answers instead (the row the group already settled on, then an Inbox copy, then
  the oldest), and the scan reports that group as `resolved_by_placement` rather
  than as a refusal. Keeping the settled row is not a tie-break detail: the
  reader's own filing changes placement, and re-deciding on it would push a
  message they had dealt with back into another account's Inbox, unread, because
  read state lives on the row and is never mirrored onto a hidden copy.
  `duplicateCopyShowsInLists` then answers both halves of the decision the same
  way. Only a row the whole-account lists read - in All Mail, not Junk, not Sent,
  Drafts, or Trash - may stand in as the original, because hiding copies behind a
  Spam-filed row would take the message out of view entirely; and only such a row
  is ever hidden, because hiding takes a row out of its own folder's list too, so
  mail the user filed in an excluded folder or reported as spam would disappear
  from the one place they would look for it. A copy is never hidden behind a row
  of its own account either. Showing a message twice is recoverable; hiding the
  only copy is not. The Trash cleanup narrows the set once more: it moves only
  copies the account holding them was **not** addressed in, because a copy of a
  message that named that account is a delivery that server made rather than a
  fetch it can be told to stop, so hidden and sweepable are deliberately not the
  same set. A scan reports what it decided (`DuplicateScanStats.Outcomes`)
  alongside what it changed, and the settings panel counts the copies one account
  holds of its own mail separately: those are two real messages on one server and
  detection never judges them, which a user looking at mail they see twice cannot
  otherwise tell from a group it never considered.
- **A mirrored label view is collapsed when a thread is drawn, never when it is
  loaded.** Gmail's All Mail is a view over mail that already lives in a real
  folder, so an account mirroring it holds two rows per delivery and a rendered
  thread showed both. `ListThreadMessagesForUser` keeps returning every physical
  row - read state, star state, mailbox filters in search, and conversation-level
  moves are all decided from it, and collapsing there took rows away from callers
  that have to reach them. `Store.CollapseThreadCopies` runs in
  `threadViewsForMessageTimed` instead, *after* every row has been marked read,
  and only it decides what is drawn. The narrow rule: a row is hidden only
  because it sits in a view over a row the thread already draws. Real folders
  always survive - two of them are two places the reader filed the message - and
  a group that is nothing but views still draws one, because archived Gmail mail
  carries no label at all and hiding the last copy of a message is never right.
  Copies two accounts received are two deliveries and stay with the detection in
  `message_duplicates.go` that judges who was addressed.
- **The copy the sender kept is not a second delivery, so a thread folds it into
  the one that arrived** (`foldSenderCopies`). Mail the reader sends from one of
  their accounts to another, or to themselves, is in Sent and in an Inbox under
  one Message-ID, and the thread drew it twice while the list counted it once.
  Detection cannot answer this: it never hides mail in Sent, and must not, or it
  leaves the Sent list too. Four properties keep the fold honest. Only a row in
  Sent, or in a label view and from one of that account's own addresses, is a
  sender's copy; a row in that account's Trash stands in for it only when no such
  row is left. It folds with exactly **one** delivery, so two folders the
  receiver filed the mail in both stay. The delivery has to name the same sender,
  because a Message-ID is the sender's to choose - which narrows a reused id and
  does not prove one, since `From` is the sender's to write too; the reader's own
  copy keeps its row in Sent and is the one drawn when it is opened from there.
  And the row drawn is the one nearest to where the thread was **opened** - that
  row, then its folder, then its account, then the delivery. Delete and Archive
  act on the drawn rows of the opened folder and Reply sends from the drawn row's
  account, so a mail opened from Sent must not be taken out of another account's
  Inbox, and a reply must not leave from an account the thread was not read in.
- **A quote is folded only when its text stands in an earlier card**
  (`threadCards` in `backend/web/thread_body.go`). A quote of mail the thread
  does not hold is the only copy the reader has, so it stays open.
- **Everything that counts or fetches for a thread view collapses first.** The
  loading dialog (`apiMessageLoadStatus`) and the prefetch run
  `CollapseThreadCopies` like the view does, or one mail held by two accounts is
  announced as "2 messages" and downloaded from both servers.
- **A drawn message has to name the rows it stands for.**
  `ThreadCopyCollapse.CopyIDs` reaches the client as `copy_ids`, and
  `markThreadUnread` marks all of them: the rows are one mail, possibly held by
  two accounts, and leaving one read keeps the conversation read in the list the
  reader just returned to. `FolderCopyIDs` (`folder_copy_ids`) names the ones in
  the drawn row's own folder, and a move of the drawn message takes those along
  and no others - a provider that files sent mail by itself leaves a second copy
  beside Rolltop's, and deleting one of them leaves the mail in Sent. `StandIn` maps a hidden row to the one drawn in its place, which
  the message view follows so a reader who opened the hidden copy still gets a
  thread containing what they asked for. That is the common path rather than a
  corner: the lists pick the newest row by date and id, and a folder mirrored
  after the one it duplicates holds the higher id.
- **A drawn row's flags are the flags of every row behind it.** It carries the
  hidden rows' state merged the way `dedupeConversationMessages` merges it - read
  only when every copy is read, starred when any of them is - or the thread would
  contradict the conversation row that was clicked to reach it. Taking a star off
  a drawn message reaches every copy it can be folded with
  (`StarCopyIDsForMessage`): a star left on a row nothing draws is one the lists
  keep showing and the reader cannot clear. Setting one reaches only the label
  views of its own account, which hold the same Gmail message. One starred copy
  is enough for the lists, and a flag put on another account's copy survives the
  reader taking the star off in another mail app.
- **Do not collapse copies on the conversation path.** `summarizeConversation`
  already dedupes by Message-ID for what a list row prints
  (`dedupeConversationMessages`), and it does so *after*
  `conversationTransferIDs` has read the ids on purpose: `message_ids` is what a
  conversation-level Move, Archive or Trash acts on, and it has to name every
  physical copy. Shrinking that set - by collapsing inside
  `ListThreadMessagesByKeysForUser`, or by moving the dedupe ahead of it - leaves
  the All Mail copy behind on a Trash the reader believed emptied the thread.
- New attachment bodies should be indexed from raw `.eml` data and then discarded, not saved as separate attachment blobs.
- **An attachment row keeps its ID for as long as the message holds that part.**
  `/attachments/<id>/download`, the inline `cid:` rewrite and the
  `attachment_preview` route all address an attachment by row ID, and a mail
  view keeps those URLs for as long as it is open. Reindexing reparses the same
  MIME parts, so rewriting the rows by deleting and inserting them renumbered
  attachments nothing about had changed and turned every URL already on screen
  into a 404 — while the attachment-index worker was running, which is most of a
  first sync. `Store.ReplaceAttachmentsForMessage` is the only way to write a
  reparsed message's rows: it matches rows to parts by position, so a reparse
  updates in place and only a message that really gained or lost a part inserts
  or deletes anything. Do not reintroduce a bulk delete of a message's
  attachments ahead of recreating them. Rows follow the parse **down** as well:
  a reparse that finds no files removes them, because a security plugin that
  drops attachments (`transform.DropAttachments`) leaves mail stored before it
  was enabled with rows for parts nothing means to serve any more. Only a parse
  that *failed* is excluded — it decided nothing, so it must not be read as an
  attachment-free message.
- `attachment_indexed_at = 0` **is** a reindex queue, and one that publishes
  from stored data only. A pending row means one of two things and only the
  index can tell them apart, so the maintenance worker asks it
  (`Search.MessageIDsIndexed`): a row that already has a document is completed
  as it stands, because enriching it with attachment text needs the raw message
  that production does not fetch in the background
  (`AllowBackgroundAttachmentHydration` stays off); a row with no document is
  indexed from the local raw message when the blob is still there and from the
  record's own fields when it is not. Never clear pending rows in bulk without
  that question - stall recovery, generation rebuilds and re-enabling search on
  a folder all queue rows through this flag expecting documents back, and
  clearing them is how a tenant's search silently ends up holding half their
  mail. Mail that is marked done and holds no document is outside both paths, so
  a drained worker sweeps for it (`requeueMissingSearchDocuments`) behind a
  count comparison whose two sides must describe the same population - a purged
  folder is in neither, or the sweep sees a gap no walk can close and re-walks
  the mailbox forever. A purged folder is nobody's backlog: the queue and the
  sweep both skip it, and the storage page names it separately so a shortfall
  that will not move is not blamed on a worker that was told to leave it.
  What re-downloads message bodies is still only the explicit rebuild - purge
  the folder's documents, then index what the folder has and the index does not
  (`rebuildMailboxSearchIndex`) - offered per account in the folder settings,
  per tenant on the admin database page, and for their own index by the reader
  on the storage page. All three go through `startSearchRebuildForUser` or the
  per-folder call it wraps. Reuse it; do not grow a second one.
- Search runs on one of two backends (`ROLLTOP_SEARCH_BACKEND`): Bleve indexes
  on `/data` (default), or `message_search` rows in PostgreSQL
  (`docs/search-postgres-plan.md`). The service type is the same either way;
  the pg mode never enters the writer gates, stall watchdog, or quarantine
  below, because a transactional row write has nothing for them to guard.
  Everything in this section about Bleve lifecycle applies to the Bleve
  backend only.
- On the Postgres backend, a message's text is stored out of line, so what a
  ranked query costs is decided by how many rows it reads that text for - not
  by how many it returns. Three rules follow, and all three were once broken at
  once, which is how a mailbox that finished indexing started answering searches
  with a gateway timeout. Anything that only concerns the page returned belongs
  outside the layer that ranks and cuts: PostgreSQL projects below the sort that
  feeds a limit, so the weight-class columns written beside the score answered
  for every candidate to report on fifty. Fuzzy matching probes a second copy of
  that text and is a fallback, never a co-equal branch - it runs when the exact
  query finds almost nothing, which is the query that was mistyped, and the gate
  that decides is a bounded count reading a property of the query, so every page
  of one search decides alike. And a caller that needs more hits than a page
  holds must ask for a bigger page, not for more pages: every page re-ranks the
  whole match set, so the loops collecting conversations or resolving a
  whole-filter delete pay the full cost again on each round.
- On the Postgres backend the ranking is what the text said; everything else
  multiplies into it, bounded. `ts_rank_cd` answers on a scale the query's width
  sets - a two-term query measures 0.51 with both terms in the subject and 0.033
  for a body mention - so a sender-history boost of up to 8 or a recency bucket
  of up to 1.6, added, is not a nudge but the ranking, and the result page
  becomes the senders someone reads most with the search term acting as a
  filter. Each nudge is normalized to at most one doubling and multiplied in, so
  it reorders comparable matches and never promotes a passing mention over a
  subject line. Membership follows the same rule structurally rather than
  arithmetically: an exact lexeme match sorts ahead of one reached by
  similarity, because a weight is allowed to be zero and the arithmetic would
  have to be re-argued after every change to one. Never add a ranking term to
  that score without deciding, in the same change, what bounds it.
- **The results list's date orders replace the ranking; they never tie-break
  it.** `search.SearchOrder` reaches both backends and both drop the score from
  the ordering outright - Bleve sorts by the `date` field, PostgreSQL by
  `date_unix` - because a reader who asked for their matches by date is asking a
  different question, and a ranking left in front of the date would answer the
  old one with a new label. The exact-match column that orders the fuzzy path is
  not even computed under a date order, since it exists only to sort by and
  costs a tsquery per candidate row. Only the list orders by date - match and
  explain ask which single message the query hit best, which stays a ranking
  question whatever order the list is drawn in, so `SearchOptions.Order` is
  applied in `pgSearchHits` rather than in the spec builder the three of them
  share.
- **The message id behind the date is a determinism device, and the two backends
  do not spell it the same way.** Same-second mail is ordinary and callers page
  these hits by offset, so the sequence has to be total or the rows sharing a
  second land differently on each request and are repeated or skipped across page
  boundaries. Bleve compares `_id` as the string it is, ordering "10" ahead of
  "9"; PostgreSQL orders by the numeric `ms.message_id` in the direction of the
  page. Both are total orders and that is all either is for - nothing above
  these backends may assume the two agree, and in particular nothing may
  re-order a collected window by a tie-break of its own. `searchConversationSeedHits`
  therefore merges rather than sorts: `orderSearchSeedsByDate` compares message
  dates and nothing else and leans on the sort being stable, so hits keep the
  order the backend gave them and only the snooze seeds move.
- **Under a date order only hits count towards the search page being
  assembled.** `searchConversationSeedHits` collects mail returning from a snooze
  before it reads the first hit. Counting those seeds towards the target takes a
  hit's place in the collected window, and since every page rebuilds that window
  from hit zero, the row a due snooze crowded off page one comes back on page
  two: the pages stop partitioning the matches. Best match keeps counting every
  seed, which is what puts returned mail at the front of a ranked result list.
- **A row prints the date the list placed it by.** `conversationSeed.ListDate`
  carries that date whenever the list decided it rather than the row, and
  `conversationViewsFromSeeds` then prints it verbatim; a zero value leaves the
  row to its own reckoning, which is the message date promoted to the snooze
  return so mail coming back from a reminder heads a list ordered by when things
  last became current. A date-ordered search sets it to the message date on every
  seed in the window, which is the only way the two stay one date: the due
  reminders are read through a capped page (200) while the reminder the row
  prints is looked up uncapped, so a rule that read the snooze return here would
  place a row by one date and head it with another as soon as a reader held more
  due snoozes than that page.
- The search index is derived state and must never hold the mail hostage. A
  Bleve write that fails drops its batch and marks the folders it touched as
  coverage nothing has verified (`search_index_state_known = 0`), which the
  folder list and the admin page already show and the rebuild acts on; it does
  not abort the mailbox, because the index is rebuildable from stored mail and a
  missed IMAP sync window is not. Only a cancelled context and a closing service
  still stop the sync, and both report it with one sentinel
  (`search.IsServiceClosingError`) rather than a second spelling per code path.
  An index that cannot be opened at all is quarantined and replaced on the spot,
  with the tenant's folders marked *before* the directory moves - a crash in
  between must leave a folder to rebuild, never one that claims to be indexed
  into an index that no longer exists. Only errors naming a damaged file qualify
  (`search.IsIndexCorruptionError`); a held lock or a full disk is a passing
  condition whose index is fine, and rebuilding on one of those answers a
  five-second problem with hours of reindexing.
- Exactly one goroutine may open a given tenant's index, and the gate that
  guarantees it (`Service.openGates`) also covers the quarantine. Two
  concurrent `bleve.Open` calls on one scorch directory block on its bolt lock
  indefinitely, and a handle closed as a duplicate takes the live index down
  with it - the surviving cache entry then answers every search with "index is
  closed" until the process restarts. Deduplicating after the open is not
  enough; the open itself has to be serialised.
- Repairing a search index must stay reachable from the admin database page.
  Rolltop is deployed as a container, so an operator with a broken index and no
  shell cannot reach `rolltop reset-search`; the SQLite-era verify/backup/repair
  buttons were rightly removed, that one was not theirs to take with them.
- What a page says about search must come from the backend in force, never from
  the data volume. `search.Service.Backend()`, `PerUserIndexBytes` and
  `FuzzyAvailable` answer for both; walking `/data` answers only for Bleve, and
  on the Postgres backend it reports an index of zero bytes and no missing
  folders for a search that is working. The admin database page and
  `/api/storage` both ask the service. Index upkeep that runs beside the request
  path registers with `Service.StartMaintenance` so the activity view can show
  it — a trigram index being built is minutes of search answering without typo
  tolerance, and a log line is not where the reader who just missed a word will
  look.
- One data directory belongs to one process, and the instance lock is taken
  before anything opens Bleve or the blob store. The database no longer needs it
  — PostgreSQL handles concurrent clients — but Bleve does, and that is now the
  whole justification. A serving start waits for the lock
  (`ROLLTOP_STARTUP_LOCK_WAIT`) because deployments overlap the old and new
  container; `reset-search` keeps failing immediately instead. Do not move any
  open ahead of the lock, and do not make `reset-search` wait.
- One **database** also belongs to one process, enforced separately: the
  directory lock is per volume and misses two deployments with their own volumes
  pointed at one DSN. `PostgresOptions.ExclusiveInstance` holds a session-scoped
  advisory lock for the store's lifetime (`backend/store/instance_lock.go`), on
  the same wait budget, and `reset-search` takes it without waiting. Without it
  both servers start, each start's `MarkRunningSyncRunsInterrupted` stamps the
  other's live sync runs interrupted, and every mailbox is fetched twice. Tests
  leave it off on purpose: they open several stores against one database.
- That lock has to be able to **expire**, and three things make it. A container
  killed without closing its connection — an OOM kill, an evicted pod — leaves
  the backend `idle` and holding the lock, and the operating system's default
  keepalives leave it there for over two hours, during which no start succeeds.
  So the lock session sets its own keepalives (about a minute to notice), the
  holder pings it every `instancePingEvery` so its silence means something, and
  a start whose wait has run out reads `pg_locks`/`pg_stat_activity` and ends a
  session that carries `instanceLockAppName` and has been silent for
  `instanceStaleAfter`. Keep all three: the ping is what distinguishes a running
  holder from an abandoned one, and without it the takeover would hand a live
  server's database to a second one. Only a marked, silent holder is taken over;
  anything else is named in the error, and `ROLLTOP_BREAK_INSTANCE_LOCK` is the
  operator's one-start override for it — which `instanceLockHolder.answering`
  refuses to apply to a holder that pinged inside the window, so an override
  left set in the environment cannot take a running server's database on the
  next overlapping deploy. A stop signal during the wait is reported as a stop,
  wrapping `context.Canceled` so `stoppedDuringStartup` keeps it out of the
  crash report — never as the second-server message; every failure inside the
  claim goes through `stoppedWaiting` first for that reason.
- The holder lookup must stay scoped to the current database. Advisory locks are
  per database and `pg_locks` is per cluster, so an unscoped query can read
  another deployment's session as this database's holder and terminate it. Its
  nullable columns are coalesced so that "not known" reads as answering, never
  as abandoned: a role that cannot see another session's row must make the start
  refuse, not make it end a session it cannot inspect.
- The schema is `backend/store/pgschema/baseline.sql`, applied to an empty
  database and recorded as one row in `schema_migrations` under a checksum over
  its text. It was derived once from the SQLite schema that preceded it; that
  derivation and its translator are gone, so the file is now **hand-owned and
  authoritative — edit it directly**, keeping the conventions its header lists.
  What that reaches is only a database that does not exist yet: editing it
  changes the recorded checksum, and a server whose database was built from an
  older version refuses to start rather than run against a schema it does not
  recognise. Changing the schema of a database already in service needs a
  migration layered on the baseline, which is `postgresMigrations` in
  `backend/store/postgres_migrations.go`: an **append-only** list of numbered,
  checksummed entries, each applied once under the schema lock inside one
  implicit transaction with the row that records it. A database's applied rows
  must always be a prefix of that list, so editing a shipped entry, renumbering
  one, or leaving a gap is refused at startup rather than guessed at. Add a
  migration; never edit the baseline for a database that already exists.
- Every schema checksum — the baseline, `postgresMigrations`, and the plugin
  migrations in `plugin_migrations` (`backend/store/plugins.go`) — hashes its
  statements through `normalizeSQL` (`backend/store/sqlnorm.go`) rather than
  hashing the source text. Layout is not part of what a statement does, so
  reformatting a shipped migration does not change its checksum; string
  literals, quoted identifiers and dollar-quoted bodies are still byte-exact,
  and comments are dropped. This is not cosmetic: byte-exact hashing meant one
  gofmt re-wrap read back as "edited after it ran" and refused startup on every
  install that had applied the migration. Changing what a statement *says* still
  needs a new migration id.
- A checksum recorded by an older build is recognised, never rewritten
  (`checksumRecognised`). Rewriting rows to the current algorithm would close
  the door behind an upgrade: the recorded checksum is what an older binary
  reads to decide whether it may run, so a rollback or a not-yet-restarted
  replica would meet the refusal the recognition exists to prevent. The cost is
  two hashes per start.
- Because those rows keep their byte-exact checksum, an install that predates
  `normalizeSQL` stays tied to the exact text it applied — normalisation frees
  the databases written since, not the ones written before. So reformatting an
  already-released migration still needs its previous checksum grandfathered,
  computed from the text as it shipped. For a plugin migration that is a line in
  `supersededPluginMigrationChecksums`, whose one entry is
  `remote_image_blocklist/001_create_rules` (re-indented before this existed);
  the core `postgresMigrations` and the baseline have no such list because
  neither has ever been reformatted, and both are already immutable by rule.
- SQL is written with `?` placeholders and translated to `$1..$n` in the driver
  (`backend/pgbind`). That is deliberate: many statements are assembled at run
  time from fragments, and numbering them in the source would mean every
  fragment knowing how many parameters the fragments before it contributed.
  Write `?`. Mixing the two styles inside one statement is refused rather than
  guessed at — `Rebind` returns a `*pgbind.MixedPlaceholderError`, because
  numbering `?` from `$1` in a statement that already says `$1` binds two
  arguments to one slot and returns another tenant's rows without failing.
- Five PostgreSQL rules the SQLite schema let us ignore, each of which produced
  a real failure during the move:
  - In `INSERT ... SELECT`, a bare parameter in the SELECT list is typed
    **before** the target column is consulted, so it defaults to `text` and is
    then rejected. Write `CAST(? AS BIGINT)` — the SQL is executed only against
    PostgreSQL, but the cast spelling stays portable.
  - `CASE WHEN ?` needs a boolean. Pass `CASE WHEN ? <> 0` for the 0/1 integers
    this schema stores booleans as.
  - `SELECT EXISTS (...)` returns a boolean, not 0/1. Scan it into a `bool`.
  - An error inside a transaction aborts the whole transaction; there is no
    recovering and carrying on the way SQLite allowed. Where a write may
    legitimately conflict, ask for that outcome — `ON CONFLICT ... DO NOTHING`
    with an empty `RETURNING` — instead of provoking the error and handling it.
  - `TEXT` holds valid UTF-8 and nothing else: an invalid byte sequence or a
    NUL byte is rejected outright (SQLSTATE 22021), where SQLite stored any
    bytes it was handed. Mail carries both, and a header written as raw
    ISO-8859-1 rather than as an encoded word is the ordinary case, not a
    corruption — so text derived from a message is repaired at the parse
    boundary with `mailparse.SanitizeText`, which reads the bad bytes as
    Windows-1252 and leaves the valid UTF-8 around them alone. `Parse`,
    `ParseDisplayBody` and `DecodeTextBytes` already do it for what they
    return; anything that produces message text outside the parser — a plugin
    that decrypted a body, an error string quoting the header it choked on —
    repeats it for its own values before storing them.
- `GROUP BY` must list every selected column that is not functionally dependent
  on a grouped primary key, and PostgreSQL derives that dependency per table:
  grouping by `mb.id` covers `mb`'s columns and none of a joined table's.
- Keep sync bounded in memory as well as in time. Anything that accumulates
  message content between commits - IMAP fetch batches, the search-index batch -
  must be bounded in **bytes**, not only in message count: mail sizes span four
  orders of magnitude, so a count-only limit lets one folder decide how much
  memory the process needs. Trim indexable text to the `backend/search` limits
  when a document is queued rather than when it is committed, and release raw
  bodies as soon as they are stored. The process also installs a soft heap
  ceiling at startup (`ROLLTOP_MEMORY_LIMIT`, `backend/memlimit`); it is a
  backstop for the unbounded case, not a licence to add one.
- In `plugins/mail_filters`, `older_than:` is the one query term that is not a
  search. It says when a rule may act, not what to look for, and the message's
  own date already answers it - so it is taken out of the query and compared
  there, and what remains decides the match. Three things follow, and all three
  were once wrong. A message that matches the rest but is still too young is
  recorded as `scheduled` in **whichever phase saw it**: restricting that to
  newly arrived mail meant a rule saved today never reached the mail already in
  the mailbox, which is the only mail an age rule was created for. A rule whose
  only term is the age matches everything its scope reaches, because the age was
  the whole condition - handing the empty string that remains to the search
  index answers no for every message instead. And exactly one scheduled row may
  wait per rule and message, enforced by a partial unique index rather than by a
  lookup the next arrival can race. Deleting still means what it means everywhere
  else here: the move is to the source account's Trash, and only emptying Trash
  touches the server.
- What a filter may **read** is the mail the whole-account lists show -
  `show_in_all_mail`, never Junk, never a hidden duplicate - and both the
  arrival hook and the backfill walk ask that question, or one of them answers
  it differently from the other. Sent and Drafts default out of All Mail, which
  is the only thing standing between "older than 30 days -> Trash" and the
  reader's own Sent folder the first time they press Backfill. What a filter may
  **write** is not scoped this way: any mailbox is a valid destination.
- A filter's move destination is either relative to the message's own account or
  one exact folder, never both, because a move cannot cross accounts: a rule
  spanning several accounts has to say "Trash" or "Archive" and let each message
  resolve its own. Trash resolves from the mailbox role. **Archive has no role**
  - in Rolltop the Archive folder is a per-account choice, held by an identity's
  `archive_mailbox_id` or the swipe mapping - so the plugin asks the host
  (`StoredMessageHost.ArchiveMailboxID`) instead of looking one up, and a filter
  archives where the header's Archive button archives. A destination that will
  not resolve records an action failure; resolving it to zero and skipping the
  move would leave a rule that has never once done what it says, with an audit
  full of matches to prove it did.
- A filter's actions happen where it matches, so evaluating a message twice
  forwards it twice. The backfill walk skips what the rule already decided on
  since the rule's own `updated_at`, which also keeps one audit row per message
  rather than one per run, and still reconsiders everything after an edit.
- **A filter marks read before it forwards or moves, and a read it could not
  push stops nothing.** Marking read is the one filter action that adds to the
  others instead of choosing between them - mail a rule forwarded, filed or
  deleted is mail with no unread badge left to answer for - and the order is what
  makes it work: `\Seen` is pushed against the UID the message still has, and the
  move is what takes that UID away, so a mark-read that ran after the move would
  be flagging the message where it no longer is. The flag travels the same
  generation-proved path the star does (`StoredMessageHost.MarkMessageRead` ->
  `Service.SetReadForMessage` + `PushReadStateForMessage`); the removed `star`
  action was a product decision, not a limit on what sync writes back.
  Three outcomes are three different words in the audit, because they are three
  different states of the message. `already_read` is mail that needed nothing -
  asking anyway is an IMAP round trip per matched message to set the flag it has.
  `queued` is local read state whose push is waiting on a mailbox generation the
  mirror cannot prove; it is not "ok", because the server does not have the flag
  yet, and it is safe because **the move refuses on exactly the same evidence**
  (`prepareMessageMove`'s generation check is `SyncReadStateForMessage`'s) - so a
  queued flag is never deleted along with the row a completed move removes.
  `failed` is a push that errored, and it deliberately does **not** return before
  the forward and the move: an evaluation row is terminal for its message, since
  the backfill skips what the rule already decided on, so aborting there would
  leave a "forward it, then delete it" rule with the mail neither forwarded nor
  deleted and nothing that ever comes back to it. The row still ends as
  `action_failed`, which is what says the rule did not do all it says.
- **Every rule in one arrival is handed the same message, so an action that
  changes it has to change the copy they share.** `ImportStoredMessage` walks the
  rules over one `StoredMessageContext`, which is why `evaluateRule` takes it by
  pointer: the first rule to mark mail read leaves the rules behind it looking at
  mail that is read, and a stale copy spends a second push on the flag the first
  one already set.
- **Forwarding is the one filter action that leaves the account, so a rule may
  limit it to the mail it saw arrive** (`Actions.ForwardNewOnly`, the default
  for a rule written in the editor). The mailbox behind a new rule holds years
  of mail, and the first Backfill of a forwarding rule without this sent a copy
  of every one of those messages - each of which the sending provider files in
  its own Sent copy, so they all came back into the reader's lists. It is not
  "do not backfill this rule": the backfill still walks that mail, matches it,
  moves it and records it. Only the forward is skipped, and the audit row says
  so (`forward: skipped_existing_mail`) rather than showing a match that sent
  nothing. Which pass a message reached the rule in is therefore load-bearing,
  not just something the audit displays, and a wait released from the age queue
  answers with the pass it was **written** in (`pass.Origin`): mail that arrived
  while the rule was running and then waited on `older_than:` is still mail this
  rule saw arrive. An origin that cannot be read as an arrival counts as a
  backfill, because the conservative answer is the one that does not forward.
- **Mail a filter forwarded is marked, never hidden** (`plugins/mail_filters/backend/forwards.go`,
  the `filter-forward` annotation). Forwarded is not dealt with, so the mark
  adds a chip and a details line and takes nothing out of a list; a reader who
  wants the mail out of the Inbox gives the rule its own Archive, which the
  editor offers beside a forward without a destination. The mark is answered
  from `plugin_mail_filter_forwards`, written only after a forward went out,
  never from a header a sender could write. A record matches its own row, or
  the row a move created for it by account, Message-ID **and** blob digest --
  forward-then-archive replaces the row in the same pass, and the Message-ID is
  the sender's to choose.

## Checks

Run before handing off:

```sh
npm run build:themes
TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable go test -p 2 ./...
```

`-p 2` bounds how many package binaries run at once. Every test does real
database I/O now, and the default — one per core — oversubscribes a small
machine badly enough that timing-sensitive tests miss deadlines they normally
clear in under a second. The same run is green at 2 and red at 4,
reproducibly; CI sets it for the same reason.

`TEST_DATABASE_URL` names a **test-local** PostgreSQL the run may create and
drop databases on; `docker compose -f compose.dev.yml up -d db` starts one. Tests
skip without it and fail when it is set but unusable, so a broken database
service cannot report a green suite that verified nothing. Each test gets its
own database, cloned from a template named after the schema — which is why a
schema change does not need any template to be cleaned up by hand.

`npm run build:themes` is a prerequisite, not a convenience: manifest validation
stats the theme CSS a plugin manifest declares, so the Go suite fails on a clean
checkout without it.

Pull request CI (`.github/workflows/pr.yml`) only runs the checks the changed
paths require: Go (`gofmt`, `go test`), frontend (`typecheck`, Vite builds),
Android (unit tests and lint), and a Docker build when the image definition
changes. Keep the path filters in that workflow's `changes` job in sync when
adding a new top-level area.

`.github/workflows/ci.yml` has three jobs. `verify` runs on every push to `main`,
and its `Classify Push` step decides whether the Go suite has to run at all. A
push straight to `main` (a one-parent commit), a change to a path the `pr.yml`
`go` filter misses, or a push it cannot diff runs the full suite: it builds the
themes, runs the Go suite, links every plugin backend with `-buildmode=plugin`,
and verifies the checked-in spam model. A normal reviewed merge — a two-parent
commit touching only covered paths — skips all of that and trusts the run the
pull request already did.

That trust is sound only when the pull request ran against the current tip of
`main`. **Enable branch protection's "Require branches to be up to date before
merging" (or a merge queue) so a pull request that went green against a stale
`main` cannot merge and break it in the gap between the suite it passed and the
tip it lands on.** That is a repository-admin setting; the workflow cannot
enforce it, and without it `verify`'s skip is a stale-green hole rather than an
optimization. It does not re-run the suite for the reviewed-merge case, so it is
not a second chance to catch two changes that are broken together — the
up-to-date requirement is what makes each pull request's own run cover that.
Keep the job lean.

Do not add `-coverprofile` to that step. Tests in `backend/web` and
`backend/syncer` build a real backend plugin and load it with `plugin.Open`,
which demands an identical build fingerprint for every shared package. Coverage
over `./...` instruments `plugins/client_side_pgp/schema` in the test binary but
not in the plugin the test builds, so 14 tests fail with "plugin was built with
a different version of package rolltop/plugins/client_side_pgp/schema". If
coverage is ever wanted again, the plugin-loading tests have to be guarded with
`testing.CoverMode()` first.

Dependabot (`.github/dependabot.yml`) proposes updates weekly for Go, npm,
Android, the images and the workflows; its pull requests pass the same checks and
are merged by a person. PostgreSQL and Node majors are left out on purpose.

`release` does the expensive packaging — Android APK, Docker image, GHCR push,
binaries, godoc — and runs only for `v*` tags and manual dispatch. Deployments
build the `Dockerfile` from source and self-hosters pull the upstream image, so
nothing consumes a per-merge `latest`. Do not move packaging back onto `main`
without a consumer that needs it.

`deploy` asks Hostim to rebuild the hosted instance and waits for it, and runs
after `verify` for `main` only. Keep both conditions: `needs: verify` stops a
deploy from being *started* behind a red merge gate, and the `main` restriction
exists because a Hostim rebuild takes no ref — it builds the branch the app
tracks, so dispatching the workflow from a tag would deploy `main`'s tip under a
tag's name. That ref-lessness also bounds what the job can claim: Hostim checks
`main` out when it starts building, so the commit that goes live is the tip at
that moment, not necessarily the one the run was triggered by. Do not let the
step summary say otherwise, and do not describe the job as gating what runs in
production. Pinning that down needs an `image:` deploy of a per-commit tag, and
therefore a per-merge image push — the thing `release` deliberately does not do.

Do not drop `wait: true`; without it the job reports success as soon as the
request is accepted, which is exactly the failure it is there to catch.

The credentials are three repository secrets: `HOSTIM_API_TOKEN`,
`HOSTIM_PROJECT` and `HOSTIM_APP`. Do not move any of them to a repository
variable to make the job conditionable again. That was the original shape —
project and app as `vars` so the job `if` could gate on them — and it failed in
the way that matters: the values were created under the Secrets tab, `vars` read
empty, the job skipped, and three merges went out over four hours behind a green
tick with no deploy and nothing in the run to say so. A skipped job leaves no
log and no summary; it is indistinguishable from a job that had nothing to do.

So the job is gated on the branch alone and always starts on `main`, and the
`Check Deploy Configuration` step decides between three states: none of the
three set is a fork and exits green, all three set requests a rebuild, and
some-but-not-all fails naming what is absent. Keep all three branches. The
runner-seconds a fork spends reaching "nothing to do" are what buys a readable
answer on every merge.

That step also reads `vars` of the same three names, purely to diagnose the
mistake above in its mirror image — credentials set, but under Variables. Keep
it. It is what turns an invisible skip into an error naming the tab to fix.

The step summary names neither app nor project, because both are secrets now.
Do not add them back for legibility.

The workflow-level `cancel-in-progress` is `false` throughout, and that is not
an oversight. Cancelling a run that is waiting on Hostim cancels the wait, not
the build: it rolls out unobserved while the successor's rebuild lands on top of
it. Serialised `main` runs are the price; GitHub keeps only one run pending per
group, so the queue never grows past one. It used to hold for non-deploying
repositories, gated on the same `vars`; `concurrency` cannot read `secrets`
either, so that distinction went with them.

Two ordering constraints in `release` must survive any refactor: the Android
step writes `frontend/public/android/{rolltop.apk,latest.json}`, which the
Docker frontend stage copies into the image, so it has to stay ahead of the
Docker build; and neither the workflow nor the `Dockerfile` may go back to a
hand-maintained plugin list — both derive the set from `plugins/*/backend`,
because the hardcoded lists had already drifted apart.

The same rule now covers the frontend half. `npm run build:plugins` is
`scripts/build-plugins.mjs`, which derives its targets from the plugins whose
`manifest.json` declares `frontend.module` — the same field the server reads to
serve the bundle, so a plugin cannot be built without being served or the
reverse.

**The Go stage builds everything in one step and throws its caches away in the
same one** (`scripts/build-go.sh`). Kaniko keeps a layer per `RUN` in memory,
and split into download/build/build-plugins this stage retained ~760 MB of
module cache and ~610 MB of build cache for the rest of a build capped at 4 GB
— against a final image of ~400 MB, so the caches, not the image, were the
memory. Ending the step with the cache directories removed leaves a layer
holding `/out` and the sources. The paths are resolved into variables *before*
the builds because the cleanup must not invoke `go` again: where the toolchain
itself lives under `GOMODCACHE`, `go clean -modcache` deletes the toolchain it
is running from and the next `go` call puts 214 MB straight back. The cost is
that `go mod download` has no layer of its own to cache across builds, which is
free while the builder runs without `--cache`; split it back apart if caching is
switched on and memory stops being the binding constraint.

**Build concurrency is bounded by memory, not cores, and the ceiling is a hard
one.** Both the plugin bundles and the `.so` links size their job count from the
cgroup memory limit — `os.totalmem()` and `nproc` report the host, which on a
capped builder is a fiction that gets the build killed rather than slowed. A
2 GB builder runs one job. This is not hypothetical: the image build was being
OOM killed and retried three times, and because the attempts share one log
stream it read as a single thirteen-minute build. `ROLLTOP_BUILD_JOBS` overrides
the frontend half when the machine is known. Raise neither default without
knowing what the builder actually has; a Go link holding `language_search`'s
124 MB embedded model set is gigabytes on its own. A plugin's stylesheet
step must stay sequential *after* its own Vite build, since `emptyOutDir` wipes
the directory both write into, and a new stylesheet needs an entry in that
file's `cssScripts` map. Forgetting is not silent: the script fails on any
manifest-declared file no step produced.

The image gets an assembled plugin tree, not the source tree —
`scripts/assemble-plugin-dist.mjs` copies each `manifest.json`, the directories
its declared assets live in, and `migrations/`. Those migrations are the trap:
they are read at startup and applied to the tenant schema, so a plugin tree
assembled without them starts a server whose plugin tables never appear. Theme
CSS is the other one — `LoadManifests` stats it and the process refuses to boot
when it is missing. Both are covered by deriving the copy set from the manifest;
keep it derived.

Sourcemaps are off in the image (`ROLLTOP_BUILD_SOURCEMAPS=0`) and on
everywhere else. They outweigh the bundles they describe, and the plugin asset
route serves whole bundle directories, so shipping them also published the
sources.

**A plugin must never reach `@phosphor-icons/react`.** Its barrel is 4,543
modules, so importing it — directly, or through `components/Icon`, or through a
host module like `SettingsUI` that a plugin pulls in — made every plugin build
transform all of them to keep a handful of glyphs, and shipped a second copy of
the host's icons. One plugin measured 4,548 modules and 222 kB before, 8 modules
and 12 kB after. `vite.plugins.config.ts` therefore redirects the host's icon
module to `frontend/src/plugins/shared/iconShim.ts`, which reads the components
the host installs in `main.tsx` — the same arrangement React already had. Render
icons in plugin code as `<Icon name="lock" />`; if a glyph is missing, add it to
the host's map in `frontend/src/components/Icon.tsx` rather than importing it
where you need it.

That redirect matches the **resolved file**, not the import specifier, and it
has to stay that way. A pattern on the specifier has to enumerate spellings, and
the first version missed one: `components/common.tsx` imports its neighbour as
`"./Icon"`, so a plugin reaching Phosphor through `common.tsx` bundled all 4,543
modules with the rule apparently in place. Reproduced both ways — 8 modules
resolved, 4,548 with the pattern. Note that the built bundle contains no literal
"phosphor" once minified, so grepping for the name proves nothing; the module
count in the build output is the signal.

**`attachment_preview` has no `frontend` block in its manifest, on purpose.**
Its UI is part of the application bundle: `ThreadView` imports
`AttachmentPreviewSlot` directly, and the slot gates itself on
`enabled_plugins`, which comes from the plugin settings table and is unrelated
to whether a manifest declares a frontend module. The runtime bundle it used to
emit was 15 MB — PDFium inlined as a 6 MB base64 data URI — and was loaded by
every user, registered in `byID`, and read by nothing: no `getRuntimePlugin`
call exists, and the module exposed neither `accountSettingsRoutes` nor
`renderMessageDetails`. Adding the block back means building and serving that
again for no reader. It is also coupled to the entry file: `index.tsx` has no
default export, so a manifest that declares a module would make
`loadRuntimePlugins` report "could not load" in settings.

Nothing in `plugins/attachment_preview/frontend/index.tsx` may reference
`./AttachmentPreviewAction` statically. That module reaches PDFium, and a static
import — or a re-export of the same binding, which is what the old
`export { AttachmentPreviewAction, PdfAttachmentViewer }` was — pins it into the
entry chunk and makes the `lazy()` beside it decorative. Vite reports this as
"dynamically imported by index.tsx but also statically imported"; treat that
warning as a build failure in review.
