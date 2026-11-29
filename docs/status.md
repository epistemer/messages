# Status

## 2026-11-24

- epistemer created the repository and delegated ownership until
  `v1.0.0` on the terms of the other neozp packages
  ([ownership.md](ownership.md)).
- Wrote [brief.md](brief.md) from Confab's outbox, auth's `Sender` and zp's
  email, SMS and push code, read as a record of needs.
- Review 0001 (Gemini 4 Neon (High); Argon was cooling down): 17 findings,
  all answered. The main changes: secret messages never touch disk, the
  outbox has its own bbolt file, small configs per transport,
  `Undeliverable` apart from `Permanent`, and `Spec[D]` with `Channels`.
- Next: epistemer's answers to the brief's open questions (§11, M0.3), then
  spikes S1–S3.

## 2026-11-29

- epistemer answered §11 (M0.3): the defaults for Q1–Q6 and Q8, and **yes to
  Q7**: push is in v0.1. D3 and §10 changed; spike S4 (push) joins S1–S3
  and must be recorded before the interface is locked.
- Next: spikes S1–S4.
- S1 (SMTP, ADR 0002): the standard library wins; both options need our own
  control-byte and cleartext guards. S2 (the outbox, ADR 0003): crash and
  at-least-once confirmed, secrets never reach the file; ordinary bodies
  stay in freed pages until reuse, so §5.3 now says deletion is logical.
  Run by Gemini 4 Argon (Medium) in worktrees outside the repo; I reviewed
  the ADRs and re-ran the tests (S1's needs Mailpit and skips without it).
- Next: S3 (auth in Confab) and S4 (push).
- S3 (auth in Confab, ADR 0004; Gemini 4 Argon (Medium) built it): all eight
  kinds fit. The brief's §9 changed: nil links allowed, `WithLocale` and
  `WithTitle` options, locale falls back to the request's. `Send` renders
  `Subject` and `HTML` only for email.
- S4 (push, ADR 0005): `Push` is a channel of the same model, one device per
  `Send`, a gone token is `Undeliverable`, Web Push (VAPID) ships as a nested
  module. The provider lookup is unchecked against the providers' pages.
- Open for epistemer (API design, in auth): F3 of ADR 0004 asks auth to add
  `Label` and `Client` to `auth.Message`, so notices can say which device or
  factor. Meanwhile the default notices stay generic.
- Next: M0.5, `docs/interface.md`, with a cross-model review, for epistemer
  to lock.

- M0.5: `docs/interface.md` drafted by Gemini 4 Argon (Medium) from the brief
  and ADRs 0002–0005; Claude read it as the cross-family review. It ends with
  eight `DECISION NEEDED` points, each with a default (§11), for epistemer.

- epistemer locked `docs/interface.md` (M0.5) with the defaults of its eight
  open points. M0 is done. Next: plan M1 onwards in the roadmap and build the
  core.

- M1, M2, smtp and webpush merged (PRs 5–8); dir, wire, messagestest, messagesschema and authmessages in PR 9. ADR 0005 now records the RFC check. Next: README, the `messages` skill, the v0.1.0 tag.

- v0.1.0 released 2026-11-29: `v0.1.0`, `webpush/v0.1.0`, `messagesschema/v0.1.0`, `authmessages/v0.1.0`. M1–M6 are built by Gemini 4 Argon (and Flash for messagestest) and reviewed by Claude; CI is green on three platforms. Interface amendments A1–A3 record built behaviour. Next: Confab replaces its outbox with `authmessages` and `dir`, which closes that part of neozp I1.

- v0.2.0 released 2026-11-29 (`v0.2.0`, `messagesschema/v0.2.0`; webpush and authmessages stay v0.1.0): amendment A4, epistemer's defaults for Confab F38–F41, with F43 fixed in the guide. Confab runs on it (example#6). Open: F42 (authmessages ships English only).
