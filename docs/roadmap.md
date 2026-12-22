# Roadmap

The design is [brief.md](brief.md). Ownership: [ownership.md](ownership.md),
delegated by epistemer on 2026-11-24. First of the three new neozp packages
(neozp decision D5).

## M0: design

| ✓ | Item | Done when |
|---|---|---|
| ☑ | M0.1 `docs/brief.md`: record of needs, idea, decisions, model, open questions with defaults | written (2026-11-24) |
| ☑ | M0.2 A review of the brief by the other model family | its findings fixed or answered ([review 0001](reviews/0001-brief.md), 2026-11-24) |
| ☑ | M0.3 epistemer answers the brief's open questions (§11) | answered 2026-11-29: the defaults, except Q7 (push in v0.1) |
| ☑ | M0.4 Spikes S1 (SMTP), S2 (the outbox), S3 (auth in Confab), S4 (push), each recorded as an ADR | ADRs 0002–0005 written (2026-11-29) |
| ☑ | M0.5 `docs/interface.md` with a cross-model review, locked by epistemer | locked 2026-11-29, with the defaults of §11 |

## M1 onwards: build (planned at the lock, 2026-11-29)

Each milestone is a PR with tests and a review; the leaf packages in M3
start as soon as M1 has merged the shared types.

| ✓ | Item | Done when |
|---|---|---|
| ☑ | M1 core types: `Channel`, `Recipient`, `Spec`, `Declare`, `Kind`, `Message`, `Envelope`, `Transport`, error markers, `Config`, `Record`, `State` (interface.md §4, §5.2) | compiles, with tests of `Declare` and the markers |
| ☑ | M2 `Send`, rendering and validation (§2 item 6), the outbox and the delivery loop, from spikes S2's code: `New`, `Run`, `Flush`, `Cancel`, `Record`, `Each`, `Compact`, `EmailLayout` | tests: at-least-once, secrets off disk, backoff, expiry, test clock |
| ☑ | M3 transports, in parallel after M1: `messages/smtp` (S1's code), `messages/dir`, `messages/webpush` (RFC 8291 test vectors), `messages/wire` | each against its tests; smtp against Mailpit in CI |
| ☑ | M4 `messagestest` and `messagesschema` (cfgx groups, pinned with `GoName`) | the package's own tests use them |
| ☑ | M5 `authmessages` (S3's code) | every auth kind, `en` and `ar` |
| ☑ | M6 docs, the `messages` skill, CI, the v0.1.0 tag | Confab deletes its outbox, which closes that part of neozp roadmap I1 |

## After v0.2.0

| ✓ | Item | Done when |
|---|---|---|
| ☑ | P1 the outbox stores protobuf records, as epistemer's rule for binary serialization asks (ADR 0006, amendment A5): `messages_records.proto`, `protoc` with a pinned `protoc-gen-go`, the generated code committed and checked in CI, a layout version, and a v0.2 JSON outbox upgraded in place | CI green; v0.3.0 tagged; Confab on it (2026-11-29) |
| ☑ | P2 amendment A6: `WithSubject` (F58), `retry.max_age` from the first attempt (F60), optional Web Push keys (F77) (ADR 0007) | CI green; v0.4.0, `messagesschema/v0.3.0`, `webpush/v0.2.0` and `authmessages/v0.2.0` tagged (2026-12-02) |
| ☑ | P3 amendment A7: `messages/dir` writes a decoded `<id>.txt` beside an Email's `.eml` (Confab F81, neozp D16) | CI green; v0.5.0 tagged (2026-12-05) |
| ☑ | P4 amendment A8: `messages/inbox`, an in-app inbox in the app's PostgreSQL (epistemer/neozp#27, ADR 0008) | CI green with the PostgreSQL job; `inbox/v0.1.0` tagged; ZaynPay's support stand-in replaced |
| ☐ | P5 amendment A9: `Box.ListUnread` in `messages/inbox` (epistemer/messages#26) | CI green with the PostgreSQL job; `inbox/v0.2.0` tagged |
