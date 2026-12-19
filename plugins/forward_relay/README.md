# Forward with sender plugin

Watches an IMAP mailbox that Rolltop does **not** mirror and forwards every new
message to one or more addresses, unchanged except for its sender. It replaces
the procmail recipe

```procmail
:0c
| $DELIVER

:0fhw
| formail -i "From: invoices@example.com"

:0
! upload@recipient.example
```

for recipients that only accept mail from a registered sender address (DATEV's
upload mail, for example).

## Behavior

- A rule holds the watched mailbox's IMAP login, the outgoing server (by default
  the same host on port 465 with the same login), the From address to send as,
  and the recipients. Passwords are encrypted with `ROLLTOP_MASTER_KEY` and never
  returned by the API.
- Creating a rule logs in to both servers once, so a wrong password is reported
  by the form rather than by a rule that keeps retrying; an edit logs in again
  to whichever server's settings or password it changed, and an edit that
  changes neither (a new name or recipient) checks nothing. The rule starts at
  the current end of the folder: **mail already in the mailbox is never
  forwarded.**
- A rule is one folder forwarded to one set of recipients. Server names, the
  `INBOX` name and recipient domains are compared without case, and the
  recipients in any order, so the same forward cannot be set up twice.
- The mailbox is read-only to the rule. It is selected `EXAMINE`-style and
  fetched with `BODY.PEEK`, so nothing is marked read, moved or deleted. Nothing
  of the mail is stored in Rolltop's mirror, blob store or search index; the
  plugin's ledger keeps only the UID, Message-ID, original sender, subject and
  outcome of each message it decided on (pruned after 180 days).
- New mail is noticed by IMAP IDLE, with a five-minute poll as the fallback.
- The copy is the original message byte for byte below its header. `From` is
  replaced (the original stays as `X-Original-From`, `Sender` as
  `X-Original-Sender`), `Return-Path`, `Delivered-To` and the DKIM/ARC
  signatures that covered the old `From` are dropped, and an `X-Rolltop-Relay`
  header carries the rule's token. The SMTP envelope sender is the From address.
- Some mail is recorded as skipped instead of sent: anything carrying the rule's
  own token (its own copy coming back, or a delivery report quoting one), other
  delivery reports and automatic replies (`Return-Path: <>`,
  `multipart/report; report-type=delivery-status`, `Auto-Submitted:
  auto-replied`), and mail the receiving server marked as spam — the copy goes
  out under your own sender, which the recipient trusts.
- A message the outgoing server refuses for a passing reason (a 4xx answer to
  `MAIL FROM`, `RCPT TO` or `DATA`) holds the rule's position and is retried with backoff, up to
  twelve attempts; a 5xx refusal is final. Either way it is recorded, and the
  rule moves on, so one bad message never stops the rule. An outage — the server
  unreachable, a dropped connection, a 421, a refused greeting, EHLO or
  STARTTLS, a login it cannot check right now —
  counts against no message: the rule waits with backoff and sends when the
  server is back. A refused login switches the rule off with "Login refused"
  until it is saved with the right password; opening the rule to do that turns
  it back on.
- A saved password is only ever sent where it already went. Pointing a rule's
  outgoing server at another host needs the mailbox password typed again.
- If the server renumbers the folder (a new `UIDVALIDITY`), the rule restarts at
  the new end of the folder and looks back to its last check, skipping what it
  already handled by Message-ID and anything that was in the folder before the
  rule began watching it. That look back is stored with the new numbering, so a
  pass interrupted part way resumes it, and its messages are retried like any
  other.
- A rule mails its owner when something goes wrong (on by default, "Email me"
  in the rule's form): when a login is refused and the rule switches itself
  off, when it has failed for two hours (and again once it works), and when
  messages could not be forwarded (one mail per sweep, naming up to twenty of
  them by subject, sender and reason). Each is sent once. The notice goes to
  the reader's primary address, from the first of their identities that can
  send and through that identity's outgoing server -- not over the rule's own
  login, which may be the thing that failed. It is marked
  `Auto-Submitted: auto-generated` and `X-Rolltop-Notice`, and no rule forwards
  a message carrying that header, even when it watches the inbox the notice
  lands in. A notice that cannot be sent is tried again every 30 minutes, and
  nothing is marked as reported until it went out; a message that fails while
  a notice is on its way is mailed with the next one. Failures from before
  notices existed, or from while they were switched off, are not mailed
  afterwards.

## Build

```sh
go build -buildmode=plugin -o plugins/forward_relay/backend/forward_relay.so ./plugins/forward_relay/backend
npm run build:plugins
```

The settings page is `/settings/account/plugins/forward-relay`.
