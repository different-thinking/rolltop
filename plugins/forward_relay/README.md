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
- Saving a rule logs in to both servers once, so a wrong password is reported by
  the form rather than by a rule that keeps retrying. The rule starts at the
  current end of the folder: **mail already in the mailbox is never forwarded.**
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
  header carries the rule's token. A message carrying the rule's own token is
  never forwarded again, so a recipient that leads back into the watched mailbox
  cannot loop. The SMTP envelope sender is the From address.
- A message the outgoing server refuses for a passing reason (4xx, connection
  lost) holds the rule's position and is retried with backoff, up to twelve
  attempts; a 5xx refusal is final. Either way it is recorded, and the rule moves
  on, so one bad message never stops the rule. A refused login switches the rule
  off with "Login refused" until it is saved with the right password.
- If the server renumbers the folder (a new `UIDVALIDITY`), the rule restarts at
  the new end of the folder and looks back to its last check, skipping what it
  already sent by Message-ID.

## Build

```sh
go build -buildmode=plugin -o plugins/forward_relay/backend/forward_relay.so ./plugins/forward_relay/backend
npm run build:plugins
```

The settings page is `/settings/account/plugins/forward-relay`.
