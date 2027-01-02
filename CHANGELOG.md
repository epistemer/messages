# Changelog

All notable changes to this module and its nested modules (`webpush`, `fcm`,
`messagesschema`, and `authmessages`). The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [Unreleased]

### Added
- `Record.Reason`, of the new type `Reason`: why a `Failed` message failed, with the values
  that `Event.Reason` has. After `ReasonUndeliverable` and `ReasonPermanent` the same message
  is refused again; after `ReasonRetryLimit` a new one may arrive. It is `""` for a message
  that hasn't failed and for one that an older version stopped. An older version still opens
  the outbox (amendment A12, proposed).
- `Messages.Erase(ctx, subject)` removes every message tagged with `WithSubject(subject)`,
  for when the app forgets somebody: their records, and what still waits, which is then never
  sent. The `Recorder` is told of none. The address of a message was never kept after the
  message ended, only the tag was (amendment A13, proposed).

### Fixed
- `messages/fcm`: a refusal says that the address is dead only with HTTP 400, and its whole
  text is read for it. It was looked for in the first 200 bytes, whatever the status was.
- `messages/fcm`: a message whose context ends while an access token is fetched returns at
  once. It waited for the one that fetches it, and when that one gave up the next had to
  ask again. One request serves all who wait now, and has 10 seconds of its own.
- `messages/fcm`: a key that was replaced is forgotten at the next message, with its access
  token, also where the new key is broken or empty. It stayed in memory, unused, until the
  next good one. Messages wait with `ErrKey` until then, as before.
- A transport that panics while `Run` or `Flush` delivers no longer ends the program: the
  message is tried again as after any other fault, until its attempts are used up, and the
  others go out. The log has the kind, the ID and the stack, and not what the panic said.
- A `Recorder` that panics is in the log the same way. It was recovered without a word.
- `inbox.WithLogger`: where a `Box` logs a kind of notice that panics, `slog.Default()`
  without it (amendment A14, proposed).

### Fixed
- `messages/inbox`: a notice whose `Also`, or the message it makes, panics no longer ends the
  program in `Relay`. It is an error of that notice, which stays and is tried once a round,
  as any that fails, and the others go out. The same holds for a `Send` that panics.
- `messages/inbox`: a notice whose `Title`, `Text` or `Link` panics has `Entry.Err` in `List`
  and `ListUnread`, and its reader gets the rest of the page.
- The stack is logged once for each kind and place, and neither the log nor the error has
  what the panic said.

## [v0.6.1, authmessages/v0.3.2] - 2026-12-28

### Fixed
- `Messages.Deliver`: a `NotAfter` that passes while the message is rendered is
  `ErrInvalidWindow`, marked `Permanent`. The transport was still called, with a
  context that had ended. A `NotBefore` still ahead is refused before anything is
  rendered.
- `authmessages`: a kind or channel of auth's that this version doesn't know is
  `Permanent`, so a job doesn't try it until its attempts are spent.

## [messagesschema/v0.4.0] - 2026-12-28

### Added
- `messagesschema.FCM()`: the group `messages.fcm`, with the secret `key`.

## [fcm/v0.1.0] - 2026-12-28

Amendment A11 (ADR 0009).

### Added
- `messages/fcm`: a `Push` transport to Android and iOS apps through Firebase Cloud
  Messaging's HTTP v1 API, with the standard library alone. An address that Firebase
  no longer knows is `Undeliverable`; a wrong key never is. `WithKey` reads the key from
  a store that people change while the app runs, and `CheckKey` says whether one is a key.

## [authmessages/v0.3.1] - 2026-12-27

### Changed
- `messages/authmessages` requires the root's v0.6.0, where v0.3.0 named the commit
  before that tag. Nothing else changed.

## [v0.6.0, authmessages/v0.3.0] - 2026-12-27

Amendment A10.

### Added
- `Messages.Deliver(ctx, to, msg) error` gives a message to its transport once,
  now, and returns what the transport said, with its marks (`IsPermanent`,
  `IsUndeliverable`, `RetryDelay`). Nothing is stored. It is for a job whose own
  record says whether the message went; everything else keeps calling `Send`.
- `authmessages.WithDeliver()`: an `auth.Sender` that delivers this way, for use
  inside a job.

## [inbox/v0.2.0] - 2026-12-22

A release of `messages/inbox`; the root and the other nested modules
are unchanged. The table is unchanged too: nothing to migrate.

### Added
- `Box.ListUnread` (amendment A9): `List` with only the notices not marked
  read, for an "unread" tab. Same order, paging, limits and rendering as
  `List`, through one implementation. Read notices are left out by the query,
  so a page is full while enough unread ones are left.

### Fixed
- `List` and `Relay` work with ids past 2147483647. PostgreSQL typed the id
  they go on from as `integer`, because the query also compared it with a
  literal, so with a larger one `List` failed on every page after the first,
  and `Relay` on going round to the oldest notice.

## [inbox/v0.1.1] - 2026-12-14

### Fixed
- `Relay` no longer lets notices that keep failing hold up newer ones. Each
  call started at the oldest notice and counted failed ones toward its limit,
  so a limit's worth of notices whose send always fails (50 by default)
  blocked every newer notice for good. A call now goes on after the last
  notice the Box's previous call looked at, and goes round to the oldest
  again, so a failed notice is retried once a round. Keep one `Box` for the
  process. Found by the cross-model review of 2026-12-14.

## [inbox/v0.1.0] - 2026-12-12

Amendment A8 ([ADR 0008](docs/adr/0008-inbox.md)), from epistemer/neozp#27.
A new nested module; the root and the other nested modules are unchanged.

### Added
- `github.com/epistemer/messages/inbox`: an in-app inbox in the app's
  PostgreSQL. `Declare`/`Spec`/`Kind.With`, `Box.Put` in the caller's
  transaction, `List` (newest first, rendered in the lister's language),
  `Unread`, `MarkRead`, `MarkAllRead`, `Erase`, and `Relay`, which hands a
  kind's other channels (`Also`, `Channels`) to the app after commit, at least
  once. `Schema` is the table for the app's migrations.

## [v0.5.0] - 2026-12-05

Amendment A7, from Confab F81 (neozp D16). Only `messages/dir` changes; the
nested modules are untouched.

### Added
- `messages/dir` writes a decoded `<id>.txt` beside each Email's `<id>.eml`: a
  short header (`To`, `Subject`, `Kind`, `Id`), a blank line, and the text
  exactly as sent. In the `.eml` a link is quoted-printable (`?token=3D...`,
  soft line breaks), so a token copied from the raw file is invalid; copy it
  from the `.txt`. The `.eml` is unchanged.

## [v0.4.0] - 2026-12-02

Amendment A6 ([ADR 0007](docs/adr/0007-retry-age-subject-optional-push.md)),
from Confab F58, F60 and F77. `messagesschema/v0.3.0`, `webpush/v0.2.0` and
`authmessages/v0.2.0` are tagged with it.

### Added
- `Message.WithSubject(id)`, `MaxSubject`, `ErrInvalidSubject`,
  `Record.Subject` and `Event.Subject`: an opaque tag of whom a message is
  about, stored in the record and copied to every event. authmessages sets it
  to the user id.

### Changed
- `retry.max_age` bounds retries and counts from the first attempt. It never
  fails a message nobody has tried, so an outage longer than the age no longer
  fails what fell due meanwhile. A body written before A6 with attempts keeps
  counting from its first due time. The outbox layout is still 1; there is
  no downgrade to v0.3.x with queued messages that carry a tag or have been
  tried (v0.3.0 rewrites them without the new fields): copy `messages.db`
  first.
- `messagesschema.WebPush()`'s keys are no longer required, so a command that
  doesn't send push loads without them. `webpush.New` refuses an empty key or
  subscriber, naming it.

### Nested modules of v0.4.0

- `authmessages/v0.2.0` tags every message with `auth.Message.User` through
  `WithSubject` (Confab F58); a user id the tag rules refuse sends untagged.
  It requires messages v0.4.0.
- `webpush/v0.2.0` refuses an unconfigured key or subscriber by name (F77).
- `messagesschema/v0.3.0` leaves the Web Push keys optional (F77).
  Both require messages v0.4.0.

## [v0.3.0] - 2026-11-29

The outbox stores protobuf records, as epistemer's rule for binary
serialization asks ([ADR 0006](docs/adr/0006-protobuf-records.md), interface
amendment A5). No exported name or signature changes. Only the root module is
tagged; `webpush/v0.1.0`, `messagesschema/v0.2.0` and `authmessages/v0.1.0`
work with it unchanged.

### Changed
- Records and bodies in the outbox's `bbolt` file are protobuf
  (`messages.store.v1`, `internal/storepb/messages_records.proto`), and
  `meta/version` holds the layout version, `1`. They were JSON.
- `messages.New` upgrades an outbox that v0.1.x or v0.2.x wrote in place, in
  its one write transaction. Queued messages keep their attempts, claim lease,
  backoff, schedule and deadline. `New` fails, changing nothing, on a value
  that isn't v0.2 JSON or a layout a newer version wrote.
- A stored value that decodes but doesn't fit its key (another ID, no
  envelope, no single channel, an unknown state) is corrupt and fails with
  `ReasonCorrupt`, as an undecodable one did.
- Times read back from the outbox (`Record.Created`, `Record.Updated`, and an
  ordinary message's `Envelope.NotAfter`) are in UTC. They kept the clock's
  zone offset before; the instant and its nanoseconds are unchanged.

### Upgrading
- Nothing to do: the first `New` on v0.3.0 upgrades the file.
- You can't go back. v0.2.x can't read protobuf and fails every queued message
  with `corrupt_record`. Copy the file before the first start if you might.
- Changing `messages_records.proto` needs `protoc` 3.21.x and libprotobuf-dev;
  `go generate ./...` regenerates the code, and CI checks it is current.

## [v0.2.0] - 2026-11-29

Amendment A4 (docs/interface.md §12), from Confab's findings F38–F41, taken
on epistemer's defaults. All additions; nothing breaks.

### Added
- `messages.OutboxConfig` and `messages.OpenOutbox`, and the
  `messages.outbox` setting in `messagesschema` (default `messages.db`).
- `messagesschema.Defaults`, `GroupWith` and `DirAt`, so an app gives
  the fragment its own transport, sender and outbox defaults.

### Changed
- `messages.New` accepts a nil translator and renders the English defaults.
- The guide shows the shutdown order (drain requests, then stop `Run`; F43).

## [v0.1.0] - 2026-11-29

The first release: the whole of the interface locked by epistemer on 2026-11-29
([docs/interface.md](docs/interface.md)). Released with `webpush/v0.1.0`,
`messagesschema/v0.1.0`, and `authmessages/v0.1.0`.

### Added

- Core declaration and rendering model in `github.com/epistemer/messages`:
  `Channel` (`Email`, `SMS`, `Push`), `Sender`, `Recipient`, `Renderer`,
  `RendererFunc`, `Spec[D]`, `Declare[D]`, `Kind[D]`, `Message` (`NotBefore`,
  `NotAfter`), and `EmailLayout` with automatic RTL/LTR direction from
  `i18n.Code(ctx).RTL`.
- Synchronous locale rendering and validation at `Send`: channel-specific part
  rendering, bare RFC 5322 email validation, E.164 SMS validation, control-byte
  refusal (`ErrControlChar`), deadline checks for secret kinds
  (`ErrMissingDeadline`, `ErrInvalidWindow`), maximum size checks
  (`ErrTooLarge`), duplicate kind detection (`ErrDuplicateKind`), and public
  errors declared with `github.com/epistemer/errors` under `errors.messages.*`.
- Durable `bbolt` outbox and in-memory secret queue (`New`, `Send`, `Each`,
  `Run`, `Flush`, `Cancel`, `Record`, `Compact`) with per-channel workers,
  claim leases (`AttemptTimeout`), exponential backoff with equal jitter,
  `RetryAfter` support, logical body deletion on terminal states (`Sent`,
  `Failed`, `Expired`, `Cancelled`), `Lost` transition for undelivered secret
  messages when `Run` stops, masked operational `slog` logging, and terminal
  `Recorder` events.
- Transport contract and error classification helpers: `Transport`,
  `TransportFunc`, `Envelope`, `Permanent`, `Undeliverable`, `RetryAfter`,
  `IsPermanent`, `IsUndeliverable`, and `RetryDelay`.
- `messages/smtp`: SMTP email transport on standard library `net/smtp` and
  `mime/multipart` with `TLSStartTLS`, `TLSImplicit`, and loopback-only
  cleartext `TLSNone`, RFC 2047 headers, quoted-printable UTF-8 bodies, and
  SMTP status classification.
- `messages/dir`: development file transport writing `<id>.eml`, `<id>.txt`,
  and `<id>.json` atomically with mode `0600`.
- `messages/wire`: `NewEmailTransport` helper selecting `messages/smtp` or
  `messages/dir` from `messages.email.transport`.
- `messages/messagestest`: in-memory recording `Outbox` (`Sent`, `Fail`),
  `Flush`, `AssertSent`, and deterministic `Clock` (`NewClock`, `Now`,
  `Advance`).
- Nested module `github.com/epistemer/messages/webpush`: Web Push transport
  implementing RFC 8030 delivery, RFC 8291 (`aes128gcm`) payload encryption,
  and RFC 8292 (VAPID ES256) authentication.
- Nested module `github.com/epistemer/messages/messagesschema`: `cfgx/dsl`
  schema groups `Group`, `SMTP`, `Dir`, and `WebPush` pinned with `GoName`.
- Nested module `github.com/epistemer/messages/authmessages`: `auth.Sender`
  implementation for `github.com/epistemer/auth`'s eight authentication message
  kinds with `Links`, `WithLocale`, and `WithTitle`.

[v0.3.0]: https://github.com/epistemer/messages/releases/tag/v0.3.0
[v0.2.0]: https://github.com/epistemer/messages/releases/tag/v0.2.0
[v0.1.0]: https://github.com/epistemer/messages/releases/tag/v0.1.0
