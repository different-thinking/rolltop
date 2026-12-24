# Remote IMAP sync plugin

Copies messages one way from a remote IMAP folder into a folder on an existing Rolltop-connected IMAP account.

## Behavior

- Each signed-in user can create multiple source-to-destination routines.
- Source credentials are encrypted with `ROLLTOP_MASTER_KEY` and never returned by the API.
- Gmail sources use `imap.gmail.com` with an app password. OAuth/XOAUTH2 is not supported yet.
- Initial and periodic runs are incremental. Enabled routines also use IMAP IDLE when the source supports it.
- Messages are appended to the destination without deleting, moving, or changing messages on the source server.
- A transfer ledger makes reconnects and retries idempotent.
- A message the destination refuses, because it is too large or malformed, does not hold up the mail behind it. It is offered again and left out after at least five refusals over at least an hour, provided the destination keeps taking other mail. The routine lists each such message with the server's reason, and the original stays on the source server. A full destination mailbox, a missing folder, a temporary error and a lost connection never lead to a message being left out, and a destination that refuses 100 messages without taking one stops the routine.
- New copies include `X-Rolltop-Sync-ID` and `X-Rolltop-Synced-At` headers. The timestamp is UTC RFC3339 and records the first transfer Rolltop confirms on the destination.
- The message's **More details** view shows the localized sync date from Rolltop's tenant-scoped provenance record rather than trusting sender-controlled headers.

## Build

```sh
go build -buildmode=plugin -o plugins/remote_imap_sync/backend/remote_imap_sync.so ./plugins/remote_imap_sync/backend
npm run build:plugins
```

The frontend settings route is `/settings/account/plugins/remote-imap-sync`.
