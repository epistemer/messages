---
name: messages
description: How to use messages (github.com/epistemer/messages), neozp's outgoing message package for email, SMS, and push notifications (Web Push, and phones through Firebase) rendered in the recipient's locale through i18n and delivered by a bbolt outbox, plus an in-app inbox in the app's PostgreSQL (messages/inbox). Use it when declaring message kinds (messages.Declare, Spec[D], Kind.Key, EmailLayout), sending or scheduling messages (Send, Deliver, Each, NotBefore, NotAfter, WithSubject, Cancel, Record, Erase, Flush, Run, Compact), opening the outbox (OpenOutbox, messages.outbox), handling bearer secrets off disk (Secret: true, Lost state), wiring email, file, push, or custom HTTP transports (messages/smtp, messages/dir, messages/wire, messages/webpush, messages/fcm, WithKey, CheckKey, Permanent, Undeliverable, RetryAfter, Recorder, Event.Subject), adding messagesschema to a cfgx schema (Group, GroupWith, Defaults, DirAt, WebPush, FCM), wiring auth.Sender with messages/authmessages, keeping in-app notices (inbox.Declare, Box.Put in the caller's pgx transaction, List, ListUnread, Unread, MarkRead, MarkAllRead, Erase, Relay to other channels, inbox.Schema), or testing delivery with messagestest.

description: How to use messages (github.com/epistemer/messages), neozp's outgoing message package for email, SMS, and push notifications (Web Push, and phones through Firebase) rendered in the recipient's locale through i18n and delivered by a bbolt outbox, plus an in-app inbox in the app's PostgreSQL (messages/inbox). Use it when declaring message kinds (messages.Declare, Spec[D], Kind.Key, EmailLayout), sending or scheduling messages (Send, Deliver, Each, NotBefore, NotAfter, WithSubject, Cancel, Record, Flush, Run, Compact), opening the outbox (OpenOutbox, messages.outbox), handling bearer secrets off disk (Secret: true, Lost state), wiring email, file, push, or custom HTTP transports (messages/smtp, messages/dir, messages/wire, messages/webpush, messages/fcm, WithKey, CheckKey, Permanent, Undeliverable, RetryAfter, Recorder, Event.Subject), adding messagesschema to a cfgx schema (Group, GroupWith, Defaults, DirAt, WebPush, FCM), wiring auth.Sender with messages/authmessages, keeping in-app notices (inbox.Declare, Box.Put in the caller's pgx transaction, List, ListUnread, Unread, MarkRead, MarkAllRead, Erase, Relay to other channels, inbox.WithLogger, inbox.Schema), or testing delivery with messagestest.
---

# Using messages

Written for **messages v0.6.1** (A10: `Deliver`; A7, v0.5.0: `messages/dir`
writes a decoded `<id>.txt` beside each `.eml`), with `authmessages/v0.3.2` (A10:
`WithDeliver`), `messagesschema/v0.3.0` and `webpush/v0.2.0` (A6: `WithSubject`,
retry age from the first attempt, optional push keys) and
`inbox/v0.2.0` (2026-12-22; A9: `Box.ListUnread`), and `fcm/v0.1.0` with
`messagesschema/v0.4.0` (A11: push to phones), alongside `cfgx`, `i18n`,
`errors`, and `auth`. Look at the version in the app's `go.mod`; if it's
newer, read the repo's `CHANGELOG.md`. The source is
https://github.com/epistemer/messages; `docs/interface.md` is the full
contract (locked, amendments in §12) and `docs/guide.md` has task-oriented
examples. Load the `i18n`, `cfgx`, and `errors` skills too, and `auth` when
wiring `authmessages`.

Release tags this skill is written for: `v0.5.0`, `v0.6.0`, `v0.6.1`, `authmessages/v0.2.0`, `authmessages/v0.3.0`, `authmessages/v0.3.1`, `authmessages/v0.3.2`, `fcm/v0.1.0`, `inbox/v0.1.1`, `inbox/v0.2.0`, `messagesschema/v0.3.0`, `messagesschema/v0.4.0`, `webpush/v0.2.0`.

## The model

- **One declaration model across `Email`, `SMS`, and `Push`.** A kind is
  declared once at package level with `messages.Declare(messages.Spec[D]{...})`.
  Every text a recipient reads is an `i18n.Key` declared in Go.
- **Render and validate synchronously at `Send`.** `Send` attaches the
  recipient's locale (`i18n.WithContext(ctx, tr, tr.Match(to.Locale))`),
  calls only the `Spec` functions for `to.Channel` (`Text` always; `Subject`
  and `HTML` for `Email`; `Subject` and `Data` for `Push`), validates addresses
  and control bytes, and returns any error before queuing.
- **Durable at-least-once outbox for ordinary messages.** Ordinary messages
  (`Secret: false`) live in a dedicated `*bbolt.DB` (`messages.OpenOutbox(cfg)`
  opens the `messages.outbox` file, default `messages.db`) holding versioned
  protobuf records (ADR 0006). Per-channel workers claim due items with a
  lease (`AttemptTimeout`), retry temporary errors with exponential backoff
  until `retry.attempts` or `retry.max_age` (counted from the first attempt,
  so an outage never fails an untried message), and delete the body when a
  terminal state (`Sent`, `Failed`, `Expired`, `Cancelled`) is reached.
- **Secrets never touch the outbox.** A kind with `Secret: true` (codes,
  recovery links, invitations) is never written to `bbolt`, requires `NotAfter`, retries
  only in memory, and becomes `Lost` if `Run` stops before delivery. The
  `messages/dir` transport does write it to a file: use `dir` only in
  development.
- **No body or raw error leaks.** No transport logs messages. Operational
  `slog` records log only `id`, `kind`, `channel`, and a masked address.
  `Record` and `Event` carry an opaque `Subject` tag (whom it was for) instead
  of the address; `Event.Address` is set solely when
  `Event.Reason == messages.ReasonUndeliverable`.
- **The inbox is a separate nested module** over the app's PostgreSQL: a
  notice is put in the event's own transaction, stored as its kind's key and
  JSON data, and rendered in the reader's language when listed.

## Names are declared once

neozp catches name bugs at build time: a kind's key is written once, in its
`Spec`, and everything else refers to the Go identifier. `Spec.Key`,
`Record.Kind`, `Event.Kind`, `inbox.Receiver.Type` and `messagestest.AssertSent`'s
`kind` are plain `string`s in the current API, so never repeat the literal:

```go
// Compare and assert by the declared kind, never "shop.order_shipped" again.
if e.Kind == OrderShipped.Key() { ... }
messagestest.AssertSent(t, emailOut, OrderShipped.Key(), addr)

// An inbox receiver type the app chooses: one const, one constructor.
const receiverCustomer = "customer"

func Customer(id ids.CustomerID) inbox.Receiver {
	return inbox.Receiver{Type: receiverCustomer, ID: id.String()}
}
```

Build links in message texts from the app's generated route builders
(`handlers`), never a repeated path literal.

## Declaring

Declare `i18n.Key`s and `messages.Kind[D]` at package level (`Declare` panics
if `Key` is empty, `Channels` is invalid, `Text` is nil, `Email` or `Push` is
set without `Subject`, `HTML` is set without `Email`, or `Data` is set without
`Push`):

```go
var (
	L10nAppTitle       = i18n.Key("branding.title", "Confab")
	L10nShippedSubject = i18n.Key("shop.order_shipped.subject", "Order %s has shipped")
	L10nShippedText    = i18n.Key("shop.order_shipped.text", "Order %s is on its way: %s")
)

type ShippedData struct {
	OrderID     string
	TrackingURL string
}

var OrderShipped = messages.Declare(messages.Spec[ShippedData]{
	Key:      "shop.order_shipped",
	Channels: messages.Email | messages.SMS,
	Subject:  func(ctx context.Context, d ShippedData) string { return L10nShippedSubject.T(ctx, d.OrderID) },
	Text: func(ctx context.Context, d ShippedData) string {
		return L10nShippedText.T(ctx, d.OrderID, d.TrackingURL)
	},
	HTML: func(ctx context.Context, d ShippedData) messages.Renderer {
		return messages.EmailLayout(L10nAppTitle,
			L10nShippedSubject.T(ctx, d.OrderID),
			L10nShippedText.T(ctx, d.OrderID, d.TrackingURL),
			d.TrackingURL)
	},
})
```

- `messages.EmailLayout(appTitle, heading, body, highlight)` renders a minimal
  inline-styled HTML document whose `lang` and `dir` follow
  `i18n.Code(ctx).RTL`, wrapping `highlight` in `<div dir="ltr">`. Pass `nil`
  for `appTitle` to omit the brand line.
- A `templ.Component` satisfies `messages.Renderer` (`Render(ctx, io.Writer) error`)
  without importing `templ`.

## Sending

```go
id, err := m.Send(ctx, messages.Recipient{
	Channel: messages.Email, // single channel: Email, SMS, or Push
	Address: u.Email,        // bare RFC 5322 (Email), E.164 (SMS), or subscription JSON (Push)
	Name:    u.Name,         // optional display name for the To header
	Locale:  u.Locale,       // BCP 47; "" uses the translator default
}, OrderShipped.With(ShippedData{OrderID: o.ID, TrackingURL: track}).
	WithSubject(u.ID.String()). // opaque tag in Record/Event, not the mail subject
	NotBefore(sendAt).NotAfter(expiresAt))
```

- **`WithSubject(id)`** tags whom the message is about (at most `MaxSubject`
  = 128 bytes of printable UTF-8, else `ErrInvalidSubject`). An activity page
  reads it from `Record.Subject` or `Event.Subject` without the address.
- **Multiple devices (`Each`):** one `Recipient` is one destination.
  `ids, err := m.Each(ctx, recipients, msg)` calls `Send` in order, puts `""`
  in `ids[i]` for a failed slot, and returns `errors.Join` of the failures, so
  one bad device token never aborts the rest.
- **Lifecycle:** open the file with `messages.OpenOutbox(cfg)` (waits at most
  5 s for the lock), run `m.Run(runCtx)` on its own context, and on shutdown
  drain the HTTP server first, then cancel `runCtx`, wait for `Run` to return,
  then close the DB. A one-shot CLI command calls `m.Flush(ctx)` before exiting.
  `messages.New` accepts a nil translator (English defaults), e.g. for `seed`.
- **Inspecting, cancelling, compacting:** `m.Record(ctx, id)` returns the
  bodyless, addressless `Record` (`Queued`, `Sent`, `Failed`, `Expired`,
  `Cancelled`, `Lost`). For a `Failed` one `Record.Reason` (type `Reason`, since A12)
  says why, with `Event.Reason`'s constants: `ReasonUndeliverable` and
  `ReasonPermanent` are for good, so don't send the same again; after
  `ReasonRetryLimit`, or `Expired` with `Attempts`, a new message may arrive. `""`
  isn't known. `m.Cancel(ctx, id)` withdraws an unclaimed `Queued`
  message. `m.Compact(dst)` compacts the outbox into another `*bbolt.DB` to
  reclaim freed pages holding deleted bodies.
- **Forgetting somebody (since A13):** `n, err := m.Erase(ctx, subject)` removes every
  message tagged with that `WithSubject`, waiting ones too, which are then never
  sent; no `Event` follows. It finds nothing without a tag, and a tag shared by two
  kinds of people erases both, so tag every message and say what the id is of:
  `customer:42`. Stop sending to them first. Call it again after an error.

## Knowing how it went: `Deliver`

`Send` returns once the message is queued. A job whose record must say "sent" or
"not sent" calls `Deliver`, which gives the message to the transport once, now, and
returns its answer. The job does the repeating:

```go
err := m.Deliver(ctx, to, LinkMail.With(data).NotAfter(expires))
switch wait, _ := messages.RetryDelay(err); {
case messages.IsPermanent(err): // also Undeliverable, a bad address, a NotAfter that has passed
	return jobs.Permanent(err)
case wait > 0:
	return jobs.RetryAfter(wait, err)
}
return err // nil: sent
```

- Nothing is stored, `Secret` or not: no `ID`, `Record`, retry or `Event`. Remove a
  dead address yourself on `messages.IsUndeliverable(err)`.
- `ErrNoTransport` and `ErrRender` are not `Permanent`. A `NotBefore` still ahead is
  `ErrInvalidWindow`: the job has the schedule.
- A lost answer means the next call may send a second one, with a new
  `Envelope.ID`: only for messages that may come twice.
- Not in a request that answers the public and not in a transaction: it can take the
  whole `attempt_timeout`. Everything that needn't know the answer calls `Send`.
- Auth's messages from inside a job: `authmessages.New(m, links,
  authmessages.WithDeliver())`, off by default. **Never use it for sign-in or
  recovery pages**: the longer wait would tell a stranger which addresses have an
  account. Give the job a Sender, and an auth, of its own.

## Secrets

- Set `Secret: true` on any kind carrying a sign-in code, recovery code,
  recovery link, or invitation link.
- Every `Secret: true` message **must** carry `.NotAfter(t)`; omitting it
  returns `messages.ErrMissingDeadline` at `Send`.
- If `Run` stops while a secret message is still `Queued`, it becomes
  `messages.Lost` and the `Recorder` gets `Event{State: messages.Lost}`.
- Never put a code or bearer token in a `Secret: false` kind: `bbolt`'s
  copy-on-write freed pages keep deleted bodies until overwritten or compacted.

## Transports

```go
// schema (messagesschema): GroupWith gives the app's own defaults
// No Transport default: email.transport stays required, so a production
// config that leaves it out fails at start instead of writing mail to disk.
var Messages = messagesschema.GroupWith(messagesschema.Defaults{
	FromAddress: "no-reply@confab.example", // makes from.address optional
	Outbox:      "data/messages.db",
}, messagesschema.SMTP(), messagesschema.DirAt("data/mail"), messagesschema.WebPush())

// main (messages/wire and messages/webpush)
db, err := messages.OpenOutbox(cfg)
emailTr, err := wire.NewEmailTransport(cfg, logger) // *smtp.Transport or *dir.Transport
wpTr, err := webpush.New(cfg)                      // only in the command that sends push
m, err := messages.New(db, cfg, tr,
	messages.WithTransport(messages.Email, emailTr),
	messages.WithTransport(messages.SMS, smsTr),
	messages.WithTransport(messages.Push, wpTr),
	messages.WithRecorder(recorder),
	messages.WithLogger(logger),
)
```

- **`messages/smtp`**: stdlib `net/smtp`. Defaults to `TLSStartTLS` (fails
  permanently without `STARTTLS`); `TLSImplicit` for port 465; `TLSNone` only
  on loopback without credentials. 550/551/553 → `Undeliverable`, other
  5xx/auth/STARTTLS → `Permanent`, 4xx/network → temporary.
- **`messages/dir`**: development transport writing `<id>.eml` (`Email`),
  `<id>.txt` (`SMS`), or `<id>.json` (`Push`) atomically, mode `0600` in a
  `0700` directory, with a startup warning: these files hold `Secret: true`
  bodies (sign-in codes, recovery and invitation links) in plain text, so
  never pick `dir` outside development, and never make it a default. An `Email` also gets a decoded
  `<id>.txt` (header `To`, `Subject`, `Kind`, `Id`, then the text exactly as
  sent): copy a mailed link from it, never from the `.eml`, whose
  quoted-printable encoding (`?token=3D...`) makes the token invalid (A7).
- **`messages/webpush`**: RFC 8030/8291/8292. `Recipient.Address` is the W3C
  subscription JSON (`endpoint`, `keys.p256dh`, `keys.auth`). 404/410 →
  `Undeliverable`, 429/503 → `RetryAfter`, payloads over 4096 bytes and other
  4xx → `Permanent`. The schema's VAPID keys aren't required (A6), so
  commands that don't push load without them; `webpush.New` fails at start,
  naming the missing key or subscriber.
- **`messages/fcm`**: Android and iOS apps through Firebase's HTTP v1 API.
  `Recipient.Address` is the app's registration token. The key is the service
  account's key file, whole: `messagesschema.FCM()` (`messages.fcm.key`), or
  `fcm.WithKey(func(ctx) (cfgx.Secret, error))` where people type it on a page
  while the app runs (check it there with `fcm.CheckKey`, whose `ErrKey` is
  public; messages after a replacement never use the old key, even while the new
  one is broken). A dead token → `Undeliverable`, 429/503 → `RetryAfter`, any
  other 400 → `Permanent`. A refused or missing key is a plain error: messages wait for
  it, so offer push only once there is a key. ADR 0009.
- **Custom transports (`Transport` / `TransportFunc`):** send `string(e.ID)` as
  the provider's idempotency key. Return `messages.Undeliverable(err)` for a
  dead address or token, `messages.RetryAfter(d, err)` for rate limits,
  `messages.Permanent(err)` for non-retryable failures, a plain `err` otherwise.
- **Removing dead tokens/addresses (`Recorder`):** when
  `e.Reason == messages.ReasonUndeliverable`, `e.Address` holds the dead
  address or subscription JSON; remove it from the app's device store
  (`e.Subject` says whose it was, if the sender tagged it).

## In-app inbox (`messages/inbox`)

```go
var (
	L10nShippedTitle = i18n.Key("shop.order_shipped.title", "Order %s has shipped")

	InboxShipped = inbox.Declare(inbox.Spec[ShippedData]{
		Key:   "shop.order_shipped.inbox",
		Title: func(ctx context.Context, d ShippedData) string { return L10nShippedTitle.T(ctx, d.OrderID) },
		Link:  func(ctx context.Context, d ShippedData) string { return orderLink(d.OrderID).URL() }, // generated builder
		// Optional: also send on other channels after commit.
		Also:     func(d ShippedData) messages.Message { return OrderShipped.With(d) },
		Channels: messages.Email,
	})
)

box := inbox.New() // one Box per process: Relay remembers where it stopped
id, err := box.Put(ctx, tx, Customer(c.ID), InboxShipped.With(data)) // in the event's pgx.Tx
entries, err := box.List(ctx, pool, Customer(c.ID), before, 50) // newest first, lister's language
unread, err := box.ListUnread(ctx, pool, Customer(c.ID), before, 50) // the same, without the read ones
n, err := box.Unread(ctx, pool, Customer(c.ID))
err = box.MarkRead(ctx, pool, Customer(c.ID), id) // ErrNotFound for another receiver's id

// After commit (or from a ticker), hand Also channels to messages.Send:
_, err = box.Relay(ctx, pool, 0, func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
	r, err := recipientFor(ctx, to, ch) // the app's lookup → messages.Recipient
	if err != nil {
		return err
	}
	_, err = m.Send(ctx, r, msg)
	return err
})
```

- Copy `inbox.Schema` into one of the app's migrations; the package runs no DDL.
- `D` is stored as JSON: keep it to ids, amounts, names. A notice whose kind
  is no longer declared (`ErrUnknownKind`) or whose data no longer decodes
  (the decode error) is listed with `Entry.Err` set and empty texts; the rest of the list is
  unharmed. `Entry.Read()` reports whether it was marked read.
- For an "unread" tab call `ListUnread`: never drop read entries from `List`'s
  pages, which leaves them short, and never query the `inbox` table yourself.
  Page both with `before` set to the last entry's `ID`, even if that entry has
  been marked read since.
- A notice that panics, in any function of its kind or in `send`, costs itself alone
  (since A14): `Entry.Err` in the lists, one of `Relay`'s errors, tried again once a
  round. Don't recover it yourself. The stack is logged once per kind, to
  `inbox.New(inbox.WithLogger(l))` or `slog.Default()`.
- `Relay` is at least once per channel; a failed channel stays for the next
  call, and failing notices never block newer ones (v0.1.1). `MarkAllRead` and
  `Erase` return rows changed. Inbox errors (`ErrReceiver`, `ErrNotice`,
  `ErrNotFound`, `ErrUnknownKind`) are plain sentinels, not `errors.Key` values.

## Testing

```go
clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
emailOut := messagestest.New()
m, err := messages.New(db, cfg, nil,
	messages.WithTransport(messages.Email, emailOut),
	messages.WithClock(clock.Now),
)

_, err = m.Send(ctx, to, OrderShipped.With(data))
messagestest.Flush(t, m)
env := messagestest.AssertSent(t, emailOut, OrderShipped.Key(), to.Address)
```

- `emailOut.Fail(err)` makes the next `Deliver` fail, once (pass
  `messages.Permanent(err)`, `messages.Undeliverable(err)`, or
  `messages.RetryAfter(d, err)` to test classification).
- `clock.Advance(d)` moves past `NotBefore`, `NotAfter`, backoffs, leases,
  `retry.max_age`, and retention.
- The inbox has no test helper: test it against a real PostgreSQL, with
  `inbox.WithClock` for the stamped times.

## Auth wiring (`messages/authmessages`)

```go
var BrandingTitle = i18n.Key("branding.title", "Confab")

sender, err := authmessages.New(m, authmessages.Links{
	Recovery: func(ctx context.Context, token string) (string, error) {
		return baseURL + recoverLink().With(url.Values{"token": {token}}).URL(), nil
	},
	Invitation: func(ctx context.Context, token string) (string, error) {
		return baseURL + acceptInviteLink().With(url.Values{"token": {token}}).URL(), nil
	},
}, authmessages.WithLocale(userLocale), authmessages.WithTitle(BrandingTitle))
```

(`recoverLink` and `acceptInviteLink` stand for the app's generated `handlers`
route builders for those pages, which return a `handlers.Link`.)

- Implements `auth.Sender` for all eight `auth.MessageKind`s across
  `messages.Email | messages.SMS`, keys `messages.auth.<kind>.{subject,text}`.
  Since v0.2.0 every message is tagged `WithSubject(auth.Message.User)`; a
  user id the tag rules refuse sends untagged.
- Code and link kinds (`MsgSignInCode`, `MsgRecoveryCode`, `MsgRecoveryLink`,
  `MsgInvitation`) are `Secret: true` with `NotAfter(am.Expires)`; notices
  (`MsgPasswordChanged`, `MsgNewDevice`, `MsgFactorAdded`, `MsgFactorRemoved`)
  are `Secret: false`.
- `Links.Recovery` or `Links.Invitation` may be `nil` until the app offers that
  flow; sending that kind then returns `authmessages.ErrMissingLinkBuilder`.
- The page a link opens only renders a POST form holding the token; the app
  calls auth's `Follow` or `Accept` in the POST, never on the GET (neozp
  D9/D10). An unsubscribe, once designed, is RFC 8058's one-click
  `List-Unsubscribe-Post`, never a GET link that unsubscribes. authmessages' keys have no labels file yet (waiting for genx).

## Pitfalls

- **Never call `Send` inside an open `bbolt` write transaction on the outbox
  DB** (it opens its own `db.Update` and deadlocks). Give the outbox its own
  file, and never open it from two processes at once.
- **Upgrades are one-way.** v0.3+ rewrites a v0.1/v0.2 JSON outbox as protobuf
  on the first `New`; v0.3 drops the fields v0.4 added (tag, first attempt).
  Copy `messages.db` first if you might go back. `New` refuses, changing
  nothing, a file a newer version wrote. Never write the buckets yourself;
  read through `Record` (an unfit value fails with `ReasonCorrupt`).
- **Always `Flush` in one-shot commands.** `Send` only queues; without `Run`
  or `Flush`, `Secret` messages die with the process.
- **Don't repeat a kind's key.** Two `*Kind`s with the same `Spec.Key` through
  one `Messages` return `ErrDuplicateKind`; `inbox.Declare` panics on a repeat.
- **`retry.max_age` is not a deadline.** It stops a message that was tried and
  kept failing; use `NotAfter` for a message that's useless late.
- **Email addresses must be bare.** Put the display name in `Recipient.Name`,
  never `"Name <addr>"` in `Address` (`ErrInvalidAddress`).
- **HTML renderers must write at least one byte** (`ErrRender`); return a nil
  `Renderer` when a message has no HTML part.
- **`WithSubject` isn't the email subject line** and must not hold an address
  or a secret: it is stored on disk and copied to every event.
- **`Relay` only hands messages to `Send`**, which queues them; delivery still
  needs `Run` (or `Flush`). There is no `messages.Once` (left to jobs).

## Working with Gemini (agy)

agy reads workspace skills from `.agents/skills/`, so this file has an
identical copy at `.agents/skills/messages/SKILL.md`, and the repository's
`GEMINI.md` tells Gemini to read it. When you brief Gemini on messages code, name
that path and ask it to read the file first; don't paste the file into the
brief.

## Keeping this skill current

This file lives in messages's repository at `.claude/skills/messages/SKILL.md`
(https://github.com/epistemer/messages), with an identical copy for agy at
`.agents/skills/messages/SKILL.md`. When the exported API changes, update this file
in the same pull request and copy it over the `.agents` copy. When you
prepare a release, bump the "Written for" line and add the new tag to the
line "Release tags this skill is written for:". CI (neozp's
`tools/agents/check`) fails when the copies differ, when the API changed but
this file didn't, and when a release or a pushed tag isn't on that line. Apps vendor
it with neozp's `tools/skills/sync`.
