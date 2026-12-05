---
name: messages
description: How to use messages (github.com/epistemer/messages), neozp's outgoing message package for email, SMS, and Web Push notifications rendered in the recipient's locale through i18n and delivered by a bbolt outbox. Use it when declaring message kinds (messages.Declare, Spec[D], EmailLayout), sending or scheduling messages (Send, Each, NotBefore, NotAfter, Cancel, Flush, Run, Compact), handling bearer secrets off disk (Secret: true, Lost state), wiring email, file, push, or custom HTTP transports (messages/smtp, messages/dir, messages/wire, messages/webpush, Permanent, Undeliverable, RetryAfter, Recorder), adding messagesschema to a cfgx schema, wiring auth.Sender with messages/authmessages, or testing delivery with messagestest.
---

# Using messages

Written for **messages v0.3.0** (2026-11-29; A5, ADR 0006: the outbox stores protobuf records and `New` upgrades a v0.2 JSON outbox in place; A4 in v0.2.0: `New` takes a nil translator, `OpenOutbox` and the `messages.outbox` key, `messagesschema.GroupWith(Defaults{…})`), with `webpush/v0.1.0`,
`messagesschema/v0.2.0`, and `authmessages/v0.1.0`, alongside `cfgx`, `i18n`,
`errors`, and `auth`. Look at the version in the app's `go.mod`; if it's newer,
read the repo's `CHANGELOG.md`. The source is `/home/epistemer/messages`;
`docs/interface.md` is the full contract (locked) and `docs/guide.md` has
task-oriented examples. Load the `i18n`, `cfgx`, and `errors` skills too.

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
  (`Secret: false`) live in a dedicated `*bbolt.DB` opened by the app (top
  bucket `"messages"`, sub-buckets `"records"` and `"bodies"` holding protobuf
  records, and `"meta"` holding the layout version; ADR 0006). Per-channel
  workers claim due items with a lease (`AttemptTimeout`), increment `Attempts`
  before calling `Transport.Deliver`, retry temporary errors with exponential
  backoff, and delete the `"bodies"` entry in the same write transaction when a
  terminal state (`Sent`, `Failed`, `Expired`, `Cancelled`) is reached.
- **Secrets never touch disk.** A kind with `Secret: true` (codes, recovery
  links, invitations) is never written to `bbolt`, requires `NotAfter`, retries
  only in memory, and becomes `Lost` if `Run` stops before delivery.
- **No body or raw error leaks.** No transport logs messages. Operational
  `slog` records log only `id`, `kind`, `channel`, and a masked address
  (`s***@confab.example`, `+20***4567`). `Recorder` events expose
  `Event.Address` solely when `Event.Reason == messages.ReasonUndeliverable`.

## Declaring

Declare `i18n.Key`s and `messages.Kind[D]` at package level (`Declare` panics
if `Key` is empty, `Channels` is invalid, `Text` is nil, `Email` or `Push` is
set without `Subject`, `HTML` is set without `Email`, or `Data` is set without
`Push`):

```go
var (
	L10nAppTitle        = i18n.Key("branding.title", "Confab")
	L10nShippedSubject  = i18n.Key("shop.order_shipped.subject", "Order %s has shipped")
	L10nShippedText     = i18n.Key("shop.order_shipped.text", "Order %s is on its way: %s")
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
		return messages.EmailLayout(
			L10nAppTitle,
			L10nShippedSubject.T(ctx, d.OrderID),
			L10nShippedText.T(ctx, d.OrderID, d.TrackingURL),
			d.TrackingURL,
		)
	},
})
```

- `messages.EmailLayout(appTitle, heading, body, highlight)` renders a minimal
  inline-styled HTML document whose `lang` and `dir` (`ltr`/`rtl`) follow
  `i18n.Code(ctx).RTL`, wrapping `highlight` in `<div dir="ltr">`. Pass `nil`
  for `appTitle` to omit the brand header line.
- A `templ.Component` satisfies `messages.Renderer` (`Render(ctx, io.Writer) error`)
  without importing `templ`.

## Sending

```go
id, err := m.Send(ctx, messages.Recipient{
	Channel: messages.Email,       // single channel: Email, SMS, or Push
	Address: "sara@confab.example", // bare RFC 5322 (Email), E.164 (SMS), or token/subscription JSON (Push)
	Name:    "Sara",               // optional display name for Email To header
	Locale:  "ar",                 // BCP 47 tag; "" uses translator default
}, OrderShipped.With(ShippedData{
	OrderID:     "ORD-42",
	TrackingURL: "https://confab.example/track/ORD-42",
}).NotBefore(sendAt).NotAfter(expiresAt))
```

- **Multiple devices (`Each`):** one `Recipient` is one destination. To notify
  all of a user's devices, call `ids, err := m.Each(ctx, recipients, msg)`.
  `Each` calls `Send` in order, puts `""` in `ids[i]` for any failed slot, and
  returns `errors.Join` of any errors so one bad device token never aborts the
  rest.
- **Lifecycle:** run `m.Run(ctx)` in the server process and wait for it to
  return on shutdown before closing the outbox `*bbolt.DB`. In a one-shot CLI
  command where `Run` is not running, call `m.Flush(ctx)` before exiting.
- **Inspecting, cancelling, compacting:** `m.Record(ctx, id)` returns the
  bodyless and addressless `Record` (`Queued`, `Sent`, `Failed`, `Expired`,
  `Cancelled`, `Lost`). `m.Cancel(ctx, id)` withdraws an unclaimed `Queued`
  message and deletes its body. `m.Compact(dst)` compacts the outbox into `dst`
  using `bbolt.Compact` to reclaim freed pages holding deleted ordinary bodies.

## Secrets

- Set `Secret: true` on any kind carrying a sign-in code, recovery code,
  recovery link, or invitation link.
- Every `Secret: true` message **must** carry `.NotAfter(t)`; omitting it
  returns `messages.ErrMissingDeadline` at `Send`.
- Secret messages never touch `bbolt`. If `Run` stops while a secret message is
  still `Queued`, `Run` transitions it to `messages.Lost`, clears its body in
  memory, and emits an `Event{State: messages.Lost}` to the `Recorder`.
- Never put a secret code or bearer token in a `Secret: false` kind: ordinary
  messages are written to `bbolt`, where copy-on-write freed pages retain
  deleted bodies on disk until overwritten or compacted.

## Transports

```go
// schema (github.com/epistemer/messages/messagesschema)
var Messages = messagesschema.Group(
	messagesschema.SMTP(),
	messagesschema.Dir(),
	messagesschema.WebPush(),
)

// main (github.com/epistemer/messages/wire and github.com/epistemer/messages/webpush)
emailTr, err := wire.NewEmailTransport(cfg, logger) // *smtp.Transport or *dir.Transport
wpTr, err := webpush.New(cfg)
m, err := messages.New(outboxDB, cfg, tr,
	messages.WithTransport(messages.Email, emailTr),
	messages.WithTransport(messages.SMS, smsTr),
	messages.WithTransport(messages.Push, wpTr),
	messages.WithRecorder(recorder),
	messages.WithLogger(logger),
)
```

- **`messages/smtp`**: stdlib `net/smtp` + `mime/multipart`. Defaults to
  `TLSStartTLS` (fails permanently if the server omits `STARTTLS`);
  `TLSImplicit` for port 465; `TLSNone` is refused unless the host is loopback
  and credentials are empty. Maps 550/551/553 recipient rejections to
  `messages.Undeliverable`, other 5xx/auth/STARTTLS failures to
  `messages.Permanent`, and 4xx/network errors to temporary errors.
- **`messages/dir`**: development transport writing `<id>.eml` (`Email`),
  `<id>.txt` (`SMS`), or `<id>.json` (`Push`) atomically with mode `0600` in a
  `0700` directory, logging a startup warning that files may contain secret
  codes. An `Email` also gets a decoded `<id>.txt` (a short header, then the
  text exactly as sent): copy a mailed link from that file, never from the
  `.eml`, whose quoted-printable encoding cuts and rewrites a link
  (`?token=3D...`) and makes its token invalid (A7).
- **`messages/webpush`**: nested module implementing RFC 8030 / 8291 (`aes128gcm`) /
  8292 (VAPID ES256). `Recipient.Address` is the W3C `webpush.Subscription`
  JSON (`endpoint`, `keys.p256dh`, `keys.auth`). Maps HTTP 404/410 to
  `messages.Undeliverable`, 429/503 (with `Retry-After`) to
  `messages.RetryAfter`, payloads over 4096 bytes and other 4xx to
  `messages.Permanent`, and 5xx/network errors to temporary errors.
- **Custom transports (`Transport` / `TransportFunc`):** send `string(e.ID)` as
  the provider's idempotency key. Return `messages.Undeliverable(err)` for a
  permanently dead address or token, `messages.RetryAfter(d, err)` for rate
  limits, `messages.Permanent(err)` for non-retryable request/auth failures,
  and a plain `err` for transient failures.
- **Removing dead tokens/addresses (`Recorder`):** register
  `messages.WithRecorder(...)`. When `e.Reason == messages.ReasonUndeliverable`,
  `e.Address` holds the full dead recipient address or subscription JSON; remove
  it from the app's user/device store.

## Testing

```go
clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
emailOut := messagestest.New()
m, err := messages.New(db, cfg, tr,
	messages.WithTransport(messages.Email, emailOut),
	messages.WithClock(clock.Now),
)

_, err = m.Send(ctx, to, OrderShipped.With(data))
messagestest.Flush(t, m)
env := messagestest.AssertSent(t, emailOut, OrderShipped.Key(), "sara@confab.example")
```

- `emailOut.Fail(err)` queues an error for the next `Deliver` call (pass
  `messages.Permanent(err)`, `messages.Undeliverable(err)`, or
  `messages.RetryAfter(d, err)` to test error classification).
- `clock.Advance(d)` advances the deterministic clock past `NotBefore`,
  `NotAfter`, retry backoffs, claim leases, and retention windows.

## Auth wiring (`messages/authmessages`)

```go
var BrandingTitle = i18n.Key("branding.title", "Confab")

sender, err := authmessages.New(m, authmessages.Links{
	Recovery: func(ctx context.Context, token string) (string, error) {
		return baseURL + "/recover?token=" + url.QueryEscape(token), nil
	},
	Invitation: func(ctx context.Context, token string) (string, error) {
		return baseURL + "/accept-invite?token=" + url.QueryEscape(token), nil
	},
},
	authmessages.WithLocale(userLocale),
	authmessages.WithTitle(BrandingTitle),
)
```

- Implements `auth.Sender` for all eight `auth.MessageKind` values across
  `messages.Email | messages.SMS` under keys `messages.auth.<kind>.{subject,text}`.
- Code and link kinds (`MsgSignInCode`, `MsgRecoveryCode`, `MsgRecoveryLink`,
  `MsgInvitation`) are `Secret: true` with `NotAfter(am.Expires)`. Notice kinds
  (`MsgPasswordChanged`, `MsgNewDevice`, `MsgFactorAdded`, `MsgFactorRemoved`)
  are `Secret: false`.
- `Links.Recovery` or `Links.Invitation` may be `nil` until the app offers that
  flow; sending that kind then returns `authmessages.ErrMissingLinkBuilder`.
- The page a recovery or invitation link opens only renders a POST form
  holding the token; the app calls auth's `Follow` or `Accept` in the POST,
  never on the GET (neozp D9/D10). An unsubscribe, once designed, is RFC 8058's
  one-click `List-Unsubscribe-Post`, never a GET link that unsubscribes.

## Pitfalls

- **Never call `Send` inside an open `bbolt` write transaction on the outbox
  DB.** `Send` opens its own `db.Update` transaction on the outbox `*bbolt.DB`
  and will deadlock if the caller already holds one on the same DB. Give the
  outbox its own `*bbolt.DB` file (D10).
- **Never open the outbox `bbolt` file from two processes at once.** `bbolt`
  takes an exclusive file lock.
- **Upgrading from v0.1 or v0.2 is one-way.** The first `messages.New` on
  v0.3+ rewrites the JSON outbox as protobuf in one transaction, keeping
  queued messages; nothing else is needed. If a value isn't one v0.2 wrote,
  or a newer version wrote the file, `New` fails and changes nothing: move
  the file aside. v0.2 can't read the upgraded file (it fails every queued
  message with `corrupt_record`), so copy the file first if you might go
  back.
- **Never write the outbox's buckets yourself.** Its layout is private and
  versioned (`internal/storepb`); read it through `Record`. A value that
  doesn't decode, or doesn't fit its key, fails with `ReasonCorrupt`.
- **Always call `m.Flush(ctx)` in one-shot CLI commands.** `Send` only queues;
  without `Run` or `Flush`, queued messages wait in `bbolt` and in-memory
  `Secret` messages are lost when the process exits.
- **Do not re-declare the same `Spec.Key` in two `*Kind` variables.** Sending a
  second `*Kind` pointer with an already-seen `Key` through the same `Messages`
  instance returns `messages.ErrDuplicateKind`.
- **Email addresses must be bare RFC 5322 addresses.** Put the display name in
  `Recipient.Name` (and `messages.email.from.name`), never `"Name <addr>"` in
  `Recipient.Address` (`messages.ErrInvalidAddress`).
- **HTML renderers must write at least one byte.** Returning a non-nil
  `Renderer` from `Spec.HTML` that writes zero bytes fails at `Send` with
  `messages.ErrRender`. Return a `nil` `Renderer` from `Spec.HTML` if a message
  instance has no HTML part.

## Working with Gemini

agy can't load skills: name this file's path in a brief and ask Gemini to read
it. For the full contract, name `/home/epistemer/messages/docs/interface.md`.

## Keeping this skill current

Claude owns the repo until v1.0.0. When the public API changes, update this
file in the same session and bump the version line.

## A6 (v0.4.0): subject tag, retry age, optional push keys

- `msg.WithSubject(userID)` tags a message with an opaque id (at most 128
  bytes of printable UTF-8, else `ErrInvalidSubject`). `Record.Subject` and
  every `Event.Subject` carry it, so an activity page can say whom a message
  was for without the address. authmessages sets it to the `auth.Message`'s
  user. It isn't the mail's subject line.
- `retry.max_age` bounds retries and counts from the first attempt. A message
  that fell due while the loop wasn't running is delivered when it returns;
  only a message that was tried and kept failing is stopped by the age.
  `NotAfter` is still the deadline for a message useless late.
- `messagesschema.WebPush()`'s keys aren't required: commands that don't
  send push load without them, and `webpush.New` fails at start naming the
  missing keys. There is no `messages.Once` yet (left to jobs), and
  authmessages' keys have no labels file (waiting for genx).
