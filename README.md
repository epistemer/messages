# messages

Message delivery for apps built on [neozp](https://github.com/epistemer/neozp):
transactional email, SMS, and Web Push notifications that people receive in
their own language through [i18n](https://github.com/epistemer/i18n).

- **One declaration model across channels.** Declare a message kind once at
  package level with `messages.Declare(messages.Spec[D]{...})`. At `Send`, the
  message is validated and rendered synchronously in the recipient's locale
  (`to.Locale`) for the target channel (`Email`, `SMS`, or `Push`).
- **At-least-once durable outbox for ordinary messages.** Ordinary messages
  (`Secret: false`) are committed to a dedicated `bbolt` outbox before `Send`
  returns and delivered asynchronously by per-channel workers with exponential
  backoff, jitter, `RetryAfter` support, and stable `Envelope.ID` /
  `Envelope.MessageID` (`<id@domain>`) across attempts.
- **Secrets never touch disk.** Kinds declared with `Secret: true` (sign-in
  codes, recovery codes, recovery links, invitations) are never written to
  `bbolt` because copy-on-write freed pages retain deleted values until
  overwritten or compacted. Secret messages live strictly in memory, require a
  `NotAfter` deadline, and transition to `Lost` if the delivery loop stops
  before delivery.
- **No body or raw error leaks.** No transport writes messages to logs.
  Operational `slog` records name only `id`, `kind`, `channel`, and a masked
  recipient address (`s***@confab.example`, `+20***4567`). `Recorder` events
  expose `Event.Address` solely when `Event.Reason == messages.ReasonUndeliverable`
  so the app can remove a bounced email or dead push subscription.

## Install

```sh
go get github.com/epistemer/messages
go get github.com/epistemer/messages/webpush        # Web Push (RFC 8030 / 8291 / 8292 VAPID)
go get github.com/epistemer/messages/fcm            # push to Android and iOS apps through Firebase
go get github.com/epistemer/messages/messagesschema # cfgx schema fragments
go get github.com/epistemer/messages/authmessages   # auth.Sender for github.com/epistemer/auth
go get github.com/epistemer/messages/inbox          # in-app inbox in the app's PostgreSQL
```

## Quickstart

Declare a kind at package level, open the outbox `bbolt.DB`, wire the email
transport (`messages/smtp` or `messages/dir`) with `messages/wire`, run the
delivery loop in the app, and send:

```go
var (
	L10nShippedSubject = i18n.Key("shop.order_shipped.subject", "Order %s has shipped")
	L10nShippedText    = i18n.Key("shop.order_shipped.text", "Order %s is on its way.")

	OrderShipped = messages.Declare(messages.Spec[string]{
		Key:      "shop.order_shipped",
		Channels: messages.Email | messages.SMS,
		Subject:  func(ctx context.Context, id string) string { return L10nShippedSubject.T(ctx, id) },
		Text:     func(ctx context.Context, id string) string { return L10nShippedText.T(ctx, id) },
	})
)

func runApp(ctx context.Context, cfg wire.EmailConfig, mcfg messages.Config, tr *i18n.Translator, log *slog.Logger) error {
	db, err := bbolt.Open("messages.db", 0o600, nil)
	if err != nil {
		return err
	}
	defer db.Close()

	emailTr, err := wire.NewEmailTransport(cfg, log) // selects messages/smtp or messages/dir
	if err != nil {
		return err
	}
	m, err := messages.New(db, mcfg, tr, messages.WithTransport(messages.Email, emailTr))
	if err != nil {
		return err
	}
	go func() { _ = m.Run(ctx) }()

	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
		Locale:  "ar",
	}, OrderShipped.With("ORD-42"))
	return err
}
```

In tests, register `messagestest.New()`, call `messagestest.Flush`, and assert
delivery with `messagestest.AssertSent`:

```go
out := messagestest.New()
m, err := messages.New(db, cfg, tr, messages.WithTransport(messages.Email, out))
_, err = m.Send(ctx, messages.Recipient{Channel: messages.Email, Address: "sara@confab.example"}, OrderShipped.With("ORD-42"))
messagestest.Flush(t, m)
env := messagestest.AssertSent(t, out, OrderShipped.Key(), "sara@confab.example")
```

## Modules and packages

| Module | Package | Purpose |
|---|---|---|
| `github.com/epistemer/messages` | `messages` | Message model (`Declare`, `Spec`, `Kind`, `Message`), localized rendering, `bbolt` outbox, delivery loop (`New`, `Send`, `Each`, `Run`, `Flush`, `Cancel`, `Record`, `Erase`, `Compact`), error markers (`Permanent`, `Undeliverable`, `RetryAfter`), and `EmailLayout` |
| | `messages/smtp` | Email transport over standard library `net/smtp` and `mime/multipart` (STARTTLS, implicit TLS, or loopback-only `none`) |
| | `messages/dir` | Development file transport writing `<id>.eml` (plus a decoded `<id>.txt` to copy links from), `<id>.txt` (SMS), and `<id>.json` atomically with mode `0600` |
| | `messages/wire` | Helper `wire.NewEmailTransport` that constructs `messages/smtp` or `messages/dir` from `messages.email.transport` |
| | `messages/messagestest` | In-memory recording `Outbox`, `Flush`, `AssertSent`, and deterministic `Clock` for tests |
| `github.com/epistemer/messages/webpush` | `webpush` | Nested module implementing Web Push delivery (RFC 8030, RFC 8291 `aes128gcm` payload encryption, and RFC 8292 VAPID ES256 authentication) |
| `github.com/epistemer/messages/fcm` | `fcm` | Nested module implementing push to Android and iOS apps through Firebase Cloud Messaging's HTTP v1 API, without Google's SDK |
| `github.com/epistemer/messages/messagesschema` | `messagesschema` | Nested module providing `cfgx/dsl` schema groups (`Group`, `SMTP`, `Dir`, `WebPush`, `FCM`) pinned with `GoName` |
| `github.com/epistemer/messages/authmessages` | `authmessages` | Nested module implementing `auth.Sender` for `github.com/epistemer/auth`'s eight authentication message kinds |
| `github.com/epistemer/messages/inbox` | `inbox` | Nested module: an in-app inbox in the app's PostgreSQL, put in the event's transaction, rendered in the reader's language when listed, with other channels relayed after commit ([ADR 0008](docs/adr/0008-inbox.md)) |

The latest releases are `v0.3.0` for the root module, `webpush/v0.1.0`, `messagesschema/v0.2.0` and `authmessages/v0.1.0` (all 2026-11-29). Since v0.3.0 the outbox stores protobuf records, and `New` upgrades a v0.1 or v0.2 outbox in place (ADR 0006).

## Status and documents

`v0.3.0` is built and tested against the locked contract in
[docs/interface.md](docs/interface.md) (locked 2026-11-29). Before `v1.0.0`,
amendments are recorded in [docs/interface.md](docs/interface.md) §12 and
[CHANGELOG.md](CHANGELOG.md).

- [docs/guide.md](docs/guide.md): task-oriented developer guide with tested examples.
- [docs/interface.md](docs/interface.md): locked developer contract.
- [docs/brief.md](docs/brief.md): design brief and record of needs.
- [docs/adr/](docs/adr/): architecture decision records for the inbox ([0008](docs/adr/0008-inbox.md)), SMTP ([0002](docs/adr/0002-smtp.md)), the outbox ([0003](docs/adr/0003-outbox.md)), auth integration ([0004](docs/adr/0004-auth-in-confab.md)), push ([0005](docs/adr/0005-push.md)), and the outbox's protobuf records ([0006](docs/adr/0006-protobuf-records.md)).
- [docs/roadmap.md](docs/roadmap.md) and [docs/status.md](docs/status.md): milestones and session log.

License: [MIT](LICENSE).
