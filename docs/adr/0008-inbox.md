# ADR 0008: an in-app inbox in the app's PostgreSQL (messages/inbox)

Status: decided by Claude on 2026-12-11 under neozp D19 (an additive change
is the package's call); epistemer can overturn any part. Interface amendment
A8. Asked for by [epistemer/neozp#27](https://github.com/epistemer/neozp/issues/27),
from ZaynPay's FN-19.

## Need

Email, SMS and Web Push leave the app. Many apps also keep notices where the
receiver reads them again inside the app: listed newest first, counted while
unread, marked when read. The issue asks that a notice be queued in the
transaction of the event that causes it, stored per receiver, rendered in the
receiver's language from i18n keys rather than stored once per language, and
optionally sent by another channel too, chosen per kind.

## Decision

A nested module, `github.com/epistemer/messages/inbox`, over the app's
PostgreSQL through pgx, like `auth/accesspg`, `auth/approval` and
`models/counter`:

- **Where notices live.** One table, `inbox`, whose SQL is `inbox.Schema`. The
  app copies it into its own migrations (neozp D17). `Box.Put` takes the
  app's `pgx.Tx`, so a rolled-back event leaves no notice.
- **What is stored.** The kind's key and its data as `jsonb`, not text. A
  notice is rendered when it is listed, with the lister's context, so through
  i18n in the reader's language, even after they change it, and a corrected
  translation reaches old notices.
- **Kinds.** `inbox.Declare(inbox.Spec[D]{Key, Title, Text, Link, Also,
  Channels})`, at package level, as with `messages.Declare`. Keys are unique
  in the program; `Declare` panics on a repeat.
- **Receivers.** A type and an id, both text, as `counter.Subject` and
  `approval.Actor`.
- **Reading.** `List` (newest first, paged by the last id seen), `Unread`,
  `MarkRead` (keeps the first time; another receiver's notice is
  `ErrNotFound`), `MarkAllRead`, and `Erase` for an app that forgets a
  receiver.
- **Other channels.** A kind with `Also` and `Channels` keeps a bitmask of
  channels still to send. `Box.Relay` hands each to the app's `Send` function
  after the notice's transaction commits, one notice per transaction under
  `for update skip locked`, and clears a channel's bit when `Send` returns nil:
  at least once, with a failed channel kept for the next call. `Send` usually
  looks up the receiver's address and calls `messages.Send`, whose outbox then
  delivers it.
- **Stale rows.** A notice whose kind is no longer declared, or whose data no
  longer fits, is listed with `Entry.Err` set and empty texts, so one stale row
  never breaks a receiver's inbox.

## Rejected

- **An `Inbox` channel in the root module.** The root's outbox is a bbolt
  file and can't join the app's PostgreSQL transaction, and an inbox is read
  back and marked, which no transport does. A separate module also keeps pgx
  out of apps that don't keep an inbox.
- **Storing rendered text per language.** It fixes the languages at send time
  and leaves old notices untranslated (the issue's second point).
- **Relaying inside `Put`.** `messages.Send` writes to bbolt, outside the
  app's transaction: a rolled-back event would still send.
- **A Relay loop of its own.** The app already runs `messages.Run`; it calls
  `Relay` on its own schedule (after each commit, or from a ticker) until
  neozp's jobs package offers watchers.

## Consequences

`messages/inbox` requires the released `messages v0.5.0` and `pgx/v5`, and
nothing else from neozp. Its tests run against PostgreSQL 16 in CI's
`postgres` job and skip elsewhere. It is tagged `inbox/v0.1.0` on its own.
