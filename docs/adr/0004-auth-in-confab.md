# ADR 0004: Spike S3, authmessages in Confab (findings F1–F6)

**Date:** 2026-11-29  
**Branch:** `spike-s3-messages` (`github.com/epistemer/example`)  
**Prototype:** `spikes/s3-authmessages/`  
**Design references:** `github.com/epistemer/messages/docs/brief.md` (§§4–9, §12 S3), ADR 0002, ADR 0003, `github.com/epistemer/auth` v0.3.0

---

## 1. Summary of What Worked

1. **All eight `auth.MessageKind` kinds fit `messages.Spec[D]` cleanly:**
   - **Secret kinds (`Secret: true`, `NotAfter(m.Expires)`):** `MsgSignInCode`, `MsgRecoveryCode` (`Spec[CodeData]`), `MsgRecoveryLink`, `MsgInvitation` (`Spec[LinkData]`). Kept strictly in memory; raw-byte inspection of `outbox.db` before and after `Flush` confirmed zero occurrences of any OTP code, recovery token, or invitation token on disk outside `messages/dir`'s `0600` `.eml`/`.txt` files.
   - **Notice kinds (`Secret: false`, no `NotAfter`):** `MsgPasswordChanged`, `MsgNewDevice`, `MsgFactorAdded`, `MsgFactorRemoved` (`Spec[struct{}]`). Stored in the `bbolt` outbox (`records` + `bodies`), delivered, and scrubbed from `bodies` on completion.
2. **Bilingual (`en` / `ar`) rendering and RTL layout:**
   - Attaching `i18n.WithContext(ctx, tr, tr.Match(to.Locale))` at `Send` rendered English and Arabic subjects, text bodies, and HTML bodies from `i18n.Key` declarations (`messages.auth.<kind>.subject` and `.text`).
   - Standard-library MIME serialization (`mime.QEncoding`, `mime/multipart`, `mime/quotedprintable`, `net/mail`) produced valid `multipart/alternative` `.eml` files with RFC 2047 Q-encoded Arabic subjects (`=?utf-8?q?...?=`) and HTML parts carrying `<html lang="ar" dir="rtl">` and `<body dir="rtl">` (from `i18n.Code(ctx).RTL`), with codes/URLs wrapped in `<div dir="ltr">` so bidirectional strings never scramble.

---

## 2. Frictions Found & Suggested Fixes

### F1 (Critical — `brief.md` §9): `authmessages.New` requires non-nil `Links.Recovery` and `Links.Invitation`, blocking apps like Confab that don't have recovery or invitation routes yet

- **Where:** `brief.md` §9 (`func New(m *messages.Messages, links Links, locale Locale) (auth.Sender, error)` — *"It refuses nil functions in links"*).
- **Friction:** In Confab today (`serve.go`, `seed.go`, `internal/admin/signin.go`), only password + emailed sign-in code (`MsgSignInCode`), remembered devices (`MsgNewDevice`), and `SetPassword` (`MsgPasswordChanged`) exist. Confab does **not** yet have `/recover` or `/invite` routes (those are scheduled for Confab iteration 3). If `authmessages.New` refuses nil `Links.Recovery` or `Links.Invitation` at startup, Confab cannot wire `authmessages` to replace `confab.Outbox` without passing dummy URL builders that point to non-existent routes.
- **Suggested fix:** Allow `Links.Recovery` and `Links.Invitation` to be `nil` at `authmessages.New` time. If `Send` later receives `auth.MsgRecoveryLink` when `Links.Recovery == nil` (or `auth.MsgInvitation` when `Links.Invitation == nil`), fail that `Send` call with a clear error (`errors.messages.auth_missing_link_builder`).

### F2 (High — `brief.md` §9): Unclear locale source when users have no stored language column (as in Confab)

- **Where:** `brief.md` §9 (`type Locale func(ctx context.Context, u auth.UserID) (string, error)`).
- **Friction:** Confab's `models.Staff` table (`ID`, `Email`, `Name`, `Disabled`, `CreatedAt`) stores no preferred locale per user; language selection in Confab is per-browser via `i18n`'s cookie (`i18n-language`) and `Accept-Language` middleware (`tr.Middleware()`), which attaches the active locale to `r.Context()`.
  - During an in-request action (`Challenge` on sign-in or recovery, `Finish` on a new device, `Enroll`, `RemoveFactor`), `ctx` passed to `auth.Sender.Send(ctx, m)` already carries the request's locale via `i18n.Code(ctx)`.
  - If an app passes `locale == nil` (or `locale` returns `""` because the user table has no locale column) and `authmessages` sets `Recipient.Locale = ""`, `Messages.Send` overwrites `ctx` with `tr.Match("")` (the deployment's default locale, English), **discarding the request's active Arabic locale** from `i18n.Code(ctx)`!
  - Conversely, admin-triggered actions (`Invite`, `ResetFactors`, `SetPassword` in `seed.go`) run in the admin's or CLI's context, not the recipient's.
- **Suggested fix:**
  1. Make `Locale` optional (`nil` allowed) in `authmessages.New` (or an option `WithLocale(Locale)`).
  2. Document the resolution order in `authmessages.Send(ctx, m)`:
     - First, if `locale != nil && m.User != ""`, call `locale(ctx, m.User)`.
     - Second, if that returns `""` (or `locale == nil`), fall back to `i18n.Code(ctx).Code` from the caller's `ctx`.
     - Third, if `ctx` has no locale (e.g., CLI `seed.go` or background job), `""` falls back to `tr`'s default locale.

### F3 (High — `auth.Message` / `brief.md` §9): Missing contextual fields on `auth.Message` for security notices and code/link templates

- **Where:** `auth.Message` in `github.com/epistemer/auth` (`Kind`, `Channel`, `To`, `User`, `Code`, `Token`, `Expires`) and `brief.md` §9.
- **Friction:**
  1. **Notice context is missing:** `MsgNewDevice`, `MsgFactorAdded`, `MsgFactorRemoved`, and `MsgPasswordChanged` carry only `User` and `To`. `auth` already knows the device label (`RememberDevice("Sara's laptop")`), the factor label/method (`FactorLabel("Sara's phone")`, `MethodPasskey`, `MethodTOTP`), and the client metadata (`Client.Addr`, `Client.UserAgent`) at the moment it emits those messages, but drops all of them when constructing `auth.Message`. As a result, `authmessages` can only render generic one-line notices (*"A new device was remembered on your account"*) instead of actionable security notices (*"A new device (\"Browser signed in to Confab\") signed in from 192.0.2.1"*).
  2. **Recipient display name is missing:** `auth.Message` has `To` (bare email address or E.164 phone) and `User` (`auth.UserID`), after `auth` already looked up `auth.User{ID, Name}` from `Directory`. Because `auth.Message` omits the user's name, `authmessages` cannot populate `messages.Recipient.Name` without a redundant database query.
  3. **TTL / remaining duration formatting:** `auth.Message.Expires` is an absolute `time.Time` (`2026-11-29T19:15:00Z`). Usable sign-in emails say *"This code expires in 15 minutes"*, not an unlocalized UTC timestamp.
- **Suggested fix:**
  - In `authmessages` (no `auth` change required): compute remaining minutes from `m.Expires` against the clock (`int(time.Until(m.Expires).Round(time.Minute).Minutes())`) and expose or pass it if needed, or keep default texts timeless unless `auth` passes lifetime.
  - In `auth` (small additive amendment to `auth.Message`): add optional informational fields `Label string` (the device label for `MsgNewDevice` or factor label/method for `MsgFactorAdded`/`MsgFactorRemoved`) and `Client Client` (for notices).

### F4 (Medium — `brief.md` §6 & §9): `authmessages` needs the app's branding title (`i18n.Ter`) for the HTML email layout

- **Where:** `brief.md` §6 (*"The package offers a minimal email layout with inline styles. It takes `dir` and `lang` from the locale (i18n's `Locale.RTL`), and the app's name as an `i18n.Ter` the app passes in, such as a white-label `branding.title`"*), versus `brief.md` §9 (`func New(m *messages.Messages, links Links, locale Locale) (auth.Sender, error)`).
- **Friction:** Review 0001 F14 specifically removed a hard-coded `branding.title` from the email layout so the app passes its title `i18n.Ter` in. However, `authmessages.New` in §9 has no parameter or option to receive the app's title `i18n.Ter` (or a custom layout). And because `i18n.Key("branding.title", ...)` in `i18n` panics or fails `tr.Load()` if registered with different default text than the app's own `branding.title` key, `authmessages` **must not** register `"branding.title"` itself.
- **Suggested fix:** Add `title i18n.Ter` (or options `WithTitle(i18n.Ter)` / `WithLayout(...)`) to `authmessages.New`. When omitted, the layout omits the header brand line rather than registering a conflicting `branding.title` key.

### F5 (Medium — `brief.md` §4 & §9): Per-kind `Channels` in `authmessages` vs `Spec` requiring `Subject` whenever `Email` is enabled

- **Where:** `brief.md` §4 (`Spec[D]{Channels: Email | SMS, Subject: ..., Text: ..., HTML: ...}`) and §9 (*"The channel comes from `auth.Message.Channel`"*).
- **Friction:** `auth` can send `MsgSignInCode`, `MsgRecoveryCode`, or `MsgInvitation` over **either** `auth.ChannelEmail` or `auth.ChannelSMS` (e.g., `Invite` falls back to SMS when a user has no email address; `Challenge` sends `MethodEmailCode` or `MethodSMSCode`). Therefore, `authmessages` must declare its kinds with `Channels: messages.Email | messages.SMS`.
  - When a dual-channel kind (`Email | SMS`) is sent to an `SMS` recipient, `Spec.Subject` and `Spec.HTML` exist on the `Kind` (because `Declare` requires `Subject` whenever `Channels & Email != 0`).
  - If `Messages.Send` unconditionally calls `Spec.Subject` and `Spec.HTML` even when `to.Channel == messages.SMS`, it wastes work rendering an HTML email layout for an SMS and populates `Envelope.Subject` / `Envelope.HTML` on an SMS envelope.
- **Suggested fix:** State explicitly in `brief.md` §4 / `docs/interface.md` that `Send` calls `Spec.Subject` and `Spec.HTML` **only** when `to.Channel == messages.Email`; for `to.Channel == messages.SMS`, `Envelope.Subject` and `Envelope.HTML` are always `""`.

### F6 (Low — Confab wiring in `serve.go` and `seed.go`): Two `bbolt` files and synchronous flushing in CLI commands

- **Where:** Confab's `serve.go` and `seed.go`, and `brief.md` D10 (§5.1).
- **Friction:**
  1. Confab currently has one `bbolt` file (`s.Store().DB()`, shared by `cfgx`, `i18n`, `auth`, and `auth/access`). Under D10, `messages` uses its own `bbolt` file, so replacing `confab.Outbox` in `serve.go` and `seed.go` adds a `bbolt.Open` / `defer outboxDB.Close()` lifecycle plus a `wg.Go(func() { m.Run(ctx) })` worker in `serve.go`.
  2. In short-lived CLI commands like `seed.go` (which calls `a.SetPassword` and could send `MsgPasswordChanged` if re-run), `Send` only enqueues to the outbox and returns before `m.Run` delivers anything; `seed.go` would exit before delivery unless it calls `m.Flush(ctx)` before closing.
- **Suggested fix:** Document in `messages` and `authmessages` that CLI commands (`seed`, admin one-offs) that don't run `m.Run(ctx)` should call `defer m.Flush(ctx)` before closing the outbox `bbolt` file.
