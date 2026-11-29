# Changelog

All notable changes to this module and its nested modules (`webpush`,
`messagesschema`, and `authmessages`). The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/).

## [v0.2.0] - 2026-11-29

Amendment A4 (docs/interface.md §12), from Confab's findings F38–F41, taken
on epistemer's defaults. All additions; nothing breaks.

### Added
- `messages.OutboxConfig` and `messages.OpenOutbox`, and the
  `messages.outbox` setting in `messagesschema` (default `messages.db`).
- `messagesschema.Defaults` and `messagesschema.GroupWith`, so an app gives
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

[v0.1.0]: https://github.com/epistemer/messages/releases/tag/v0.1.0
