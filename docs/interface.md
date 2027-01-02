# messages — Developer Interface (v0.1, locked)

> Status: **locked by epistemer on 2026-11-29** (roadmap M0.5), with the defaults
> of the eight points in §11. Drafted the same day from
> the design brief ([brief.md](brief.md) §§4–10) and spikes S1–S4
> ([ADR 0002](adr/0002-smtp.md), [ADR 0003](adr/0003-outbox.md),
> [ADR 0004](adr/0004-auth-in-confab.md), [ADR 0005](adr/0005-push.md)).
> Any change after the lock needs an explicit amendment, recorded in §12.
>
> Section numbers §§4–10 follow the brief's so cross-references hold. Open
> points where the brief and ADRs are silent or need confirmation before the
> lock were listed in §11; epistemer took the default of each.

## 1. Modules and packages

| Module | Package | What | Depends on |
|---|---|---|---|
| `github.com/epistemer/messages` | `messages` | Message model, rendering, `bbolt` outbox, delivery loop, `Compact`, and minimal HTML email layout (§4, §5, §6, §8) | `bbolt`, `i18n`, `errors` |
| | `messages/smtp` | Email transport over stdlib `net/smtp` and `mime/multipart` (§5.2, §8, ADR 0002) | `cfgx` (for `cfgx.Secret`) |
| | `messages/dir` | Development file transport writing `.eml`, `.txt`, and `.json` files atomically with mode `0600` (§5.2, §8) | |
| | `messages/wire` | Configuration helper that builds the email `Transport` from `messages.email.transport` (§8) | `messages/smtp`, `messages/dir` |
| | `messages/messagestest` | Recording test `Outbox`, `Flush`, `AssertSent`, and deterministic `Clock` (§7) | |
| `github.com/epistemer/messages/messagesschema` | `messagesschema` | `cfgx/dsl` schema fragments for `messages`, `messages.email`, `messages.smtp`, `messages.dir`, `messages.webpush`, and `messages.fcm` (§8) | `cfgx/dsl` |
| `github.com/epistemer/messages/fcm` | `fcm` | Push to Android and iOS apps through Firebase Cloud Messaging's HTTP v1 API (§5.2.4, §8, ADR 0009) | `cfgx` (for `cfgx.Secret`) |
| `github.com/epistemer/messages/webpush` | `webpush` | Web Push transport over RFC 8030, RFC 8291 (payload encryption), and RFC 8292 (VAPID) (§5.2, §8, ADR 0005) | `cfgx` (for `cfgx.Secret`) |
| `github.com/epistemer/messages/authmessages` | `authmessages` | `auth.Sender` implementation with default i18n texts and HTML layout for `auth`'s eight message kinds (§9, ADR 0004) | `auth`, `i18n`, `errors` |
| `github.com/epistemer/messages/inbox` | `inbox` | In-app inbox in the app's PostgreSQL: notices put in the event's transaction, rendered when listed, read and marked; other channels relayed after commit (§9a, amendment A8, ADR 0008) | `messages`, `pgx/v5` |

## 2. Guarantees

1. **At-least-once delivery for ordinary messages (D15, §5.3, ADR 0003).** An
   ordinary message (`Secret: false`) is committed to the `bbolt` outbox before
   `Send` returns. A worker claims it and persists the incremented `Attempts`
   count and a claim lease (`now + AttemptTimeout`) before calling
   `Transport.Deliver`. A process crash between `Deliver` and the outbox update
   can deliver the message twice after the lease expires; `Envelope.ID` (for
   SMS provider idempotency keys) and `Envelope.MessageID` (`<id@domain>`, for
   email deduplication) remain identical across attempts. Push providers accept
   no idempotency key, so a duplicate push notification may be displayed twice
   (ADR 0005).
2. **Secrets never touch disk (D5, §5.4, ADR 0003).** A kind declared with
   `Spec.Secret: true` (such as a sign-in code, recovery code, recovery link,
   or invitation) is never written to `bbolt` — neither its envelope nor its
   recipient address — because `bbolt` retains deleted values in freed
   copy-on-write pages until later transactions reuse them or the file is
   compacted. A secret message lives strictly in memory, requires a non-zero
   `NotAfter`, is retried in memory until `NotAfter`, becomes `Lost` if the
   delivery loop stops before it is sent, and disappears on a crash.
3. **Logical body deletion for ordinary messages (§5.3, ADR 0003).** Once an
   ordinary message reaches a terminal state (`Sent`, `Failed`, `Expired`, or
   `Cancelled`), its entry is deleted from the `bodies` bucket in the same
   write transaction, leaving only a bodyless and addressless `Record` in
   `records` until `retention` pruning. Because `bbolt` is copy-on-write, freed
   leaf pages remain in the file until overwritten by subsequent writes or
   compacted with `Messages.Compact`. Therefore, ordinary kinds must never
   carry secrets.
4. **No message body or raw transport error in logs or events (D13, D16,
   §5.5).** No transport writes messages to the log. Operational logs (`slog`)
   name only `id`, `kind`, `channel`, and a masked recipient address
   (`a***@example.com`, `+20***4567`), never a subject, body, token, or raw
   transport error string. A transport or `Recorder` that panics is logged with its
   stack and the type of what it panicked with, or the words of the Go runtime
   where those are it. `Recorder` events carry only an error kind in
   `Event.Reason`, and include `Event.Address` solely on `Undeliverable`
   events so the app can remove a dead email address or push token (§5.3,
   §5.5).
5. **Render and validate synchronously at `Send` (D6, D12, §4, §6, ADR 0002,
   ADR 0004).** `Send` validates the recipient and schedule, attaches the
   recipient's locale (`i18n.WithContext(ctx, tr, tr.Match(to.Locale))`),
   renders only the parts for `to.Channel`, checks the rendered envelope size
   and header safety, and returns any error directly to the caller before
   queuing.
6. **Every `Send` validation check (§4, §5.1, §8, ADR 0002, ADR 0004).** `Send`
   refuses:
   - a zero or multi-bit `to.Channel`, or a channel outside the kind's
     `Spec.Channels` (`ErrChannelNotAllowed`);
   - a channel for which no `Transport` was registered with `WithTransport`
     (`ErrNoTransport`);
   - a kind key already sent through this `Messages` instance by a different
     `*Kind` pointer (`ErrDuplicateKind`);
   - an address that does not fit `to.Channel` (`ErrInvalidAddress`):
     - `Email`: must parse with `net/mail.ParseAddress` as a bare address
       (`parsed.Name == ""` and `parsed.Address == to.Address`);
     - `SMS`: must match E.164 (`^\+[1-9][0-9]{6,14}$`);
     - `Push`: must be non-empty (and for `messages/webpush`, a valid Web Push
       subscription JSON or endpoint as specified in §5.2.3);
   - `\r`, `\n`, or any ASCII control byte (`< 0x20` or `== 0x7f`) in
     `to.Address`, `to.Name`, configured `From.Address` or `From.Name`, or the
     rendered `Subject` (`ErrControlChar`);
   - a `Secret` kind without a `NotAfter` deadline (`ErrMissingDeadline`);
   - a non-zero `NotAfter` that is not after the current clock time (`now`), or
     not after a non-zero `NotBefore` (`ErrInvalidWindow`);
   - an `HTML` renderer that returns an error or writes zero bytes
     (`ErrRender`);
   - a rendered envelope whose total byte size (`len(Subject) + len(Text) +
     len(HTML)` plus `Data` key/value bytes) exceeds `MessagesMaxSize()`
     (`ErrTooLarge`).

## 3. Decisions

| # | Topic | Decision | Who |
|---|---|---|---|
| D1 | Name | `github.com/epistemer/messages`, package `messages` | epistemer |
| D2 | Order | First of the three new packages, from Confab's outbox and `auth`'s `Sender` | epistemer (neozp D5) |
| D3 | Channels in v0.1 | `Email`, `SMS`, and `Push`. Push shares the same model and envelope (one device per `Send`, `Subject` as title, `Text` as body, `Data` as payload map, `NotAfter` as TTL) and ships `messages/webpush` | epistemer (Q7, 2026-11-29); ADR 0005 |
| D4 | Delivery | Asynchronous delivery loop with per-channel workers, exponential backoff, and deadlines; ordinary messages persist in a `bbolt` outbox | epistemer (Q1, 2026-11-29); ADR 0003 |
| D5 | Secrets | A message marked `Secret` is never written to disk; it is retried in memory until `NotAfter` and lost on a crash | epistemer (Q3, 2026-11-29); ADR 0003 |
| D6 | Rendering | At `Send`, in the recipient's locale (`tr.Match(to.Locale)`). `Subject` and `HTML` run only for `Email`, `Subject` and `Data` for `Push`, and `Text` for all channels | epistemer (Q2, 2026-11-29); ADR 0004 (F5) |
| D7 | Texts | Every text a recipient reads is an `i18n.Key` declared in Go; no generator | Claude |
| D8 | Bodies | A text body always; HTML optional for `Email` through `Renderer` (`Render(ctx, io.Writer) error`), satisfied by `templ.Component` without importing `templ` | epistemer (Q6, 2026-11-29) |
| D9 | `auth` | Nested module `messages/authmessages` implements `auth.Sender` for `auth`'s eight message kinds, with optional `Links`, `WithLocale`, and `WithTitle` | epistemer (Q5, 2026-11-29); ADR 0004 (F1, F2, F4) |
| D10 | Storage | The outbox lives in its own `*bbolt.DB` opened by the app, under top-level bucket `"messages"` (configurable via `WithBucket`) with sub-buckets `"records"` and `"bodies"` | epistemer (Q4, 2026-11-29); ADR 0003 |
| D11 | Configuration | Small getter interfaces per part (`messages.Config`, `smtp.Config`, `dir.Config`, `webpush.Config`, `wire.Config`), `messagesschema` cfgx groups pinned with `GoName`, and `messages/wire` for email transport selection | Claude (review 0001 F3) |
| D12 | Addresses | `Email`: bare RFC 5322 address; `SMS`: E.164; `Push`: device token or subscription. Control bytes (`< 0x20` or `0x7f`) refused in addresses, names, and subjects at `Send` and in `messages/smtp` | Claude; ADR 0002 |
| D13 | Logging | `log/slog` (`slog.Default()` unless `WithLogger`), logging `id`, `kind`, `channel`, and masked address (`a***@example.com`, `+20***4567`), never a body or transport error text | Claude |
| D14 | Errors | Public errors declared with `errors.Key` under `errors.messages.<name>`, with `errors.Kind` | Claude |
| D15 | Guarantee | At-least-once for ordinary messages, with stable `Envelope.ID` and `Envelope.MessageID` across attempts | Claude; ADR 0003 |
| D16 | No log transport | No transport writes messages to the log, ever | Claude |
| D17 | Jobs | The delivery loop is this package's own; it does not wait for `jobs` | Claude |
| D18 | Declaration shape | `Spec[D]` struct literal passed to `Declare[D]`, generic only at declaration | epistemer (Q8, 2026-11-29) |
| D19 | SMTP implementation | Standard library `net/smtp` + `mime/multipart` + `mime/quotedprintable` + `mime.QEncoding`, sharing the RFC 5322 serializer with `messages/dir` | Claude; ADR 0002 |

## 4. `messages` — Model and declarations

```go
package messages // import "github.com/epistemer/messages"

// ID uniquely identifies a queued or delivered message (128 random bits, 32 lowercase hex characters).
type ID string

// Channel is a bitmask of delivery channels a kind supports, or the single channel of a Recipient.
type Channel int

const (
	Email Channel = 1 << iota // Email delivery (SMTP or development .eml file).
	SMS                       // SMS delivery to an E.164 phone number.
	Push                      // Push notification to a single device token or subscription (ADR 0005).
)

// String returns "email", "sms", "push", a "|" combination for bitmasks, or "channel(N)".
func (c Channel) String() string

// Sender is the fixed From address and optional display name stamped on an Email envelope at Send.
type Sender struct {
	Address string // Bare RFC 5322 email address.
	Name    string // Optional display name; RFC 2047-encoded by email transports.
}

// Recipient identifies who receives a message, on which single channel, and in which locale.
type Recipient struct {
	Channel Channel // Single channel: Email, SMS, or Push.
	Address string  // Bare email address (Email), E.164 number (SMS), or device token / subscription (Push).
	Name    string  // Optional display name for Email To header.
	Locale  string  // BCP 47 locale tag; empty uses the translator's default locale.
}

// Renderer renders an HTML email body into w; a templ.Component satisfies it without importing templ.
type Renderer interface {
	Render(ctx context.Context, w io.Writer) error
}

// RendererFunc adapts a function to the Renderer interface.
type RendererFunc func(ctx context.Context, w io.Writer) error

// Render calls f(ctx, w).
func (f RendererFunc) Render(ctx context.Context, w io.Writer) error

// Spec declares a kind of message and the functions that render its parts from data of type D.
type Spec[D any] struct {
	Key      string                                           // Permanent identifier, unique across the app.
	Channels Channel                                          // Bitmask of allowed channels: Email, SMS, Push.
	Secret   bool                                             // When true, never touches disk and requires NotAfter.
	Subject  func(ctx context.Context, d D) string            // Required when Channels includes Email or Push (title).
	Text     func(ctx context.Context, d D) string            // Required for all kinds (SMS text, email plain part, push body).
	HTML     func(ctx context.Context, d D) Renderer          // Optional; allowed only when Channels includes Email.
	Data     func(ctx context.Context, d D) map[string]string // Optional; allowed only when Channels includes Push (ADR 0005).
}

// Kind is a validated, reusable message declaration for payload type D.
type Kind[D any] struct{ /* unexported */ }

// Declare validates spec and returns a new Kind; it panics if Key is empty, Channels has no valid bits,
// Text is nil, Email or Push is enabled without Subject, HTML is set without Email, or Data is set without Push.
func Declare[D any](spec Spec[D]) *Kind[D]

// Key returns the permanent key declared in Spec.Key.
func (k *Kind[D]) Key() string

// With binds payload d to k and returns a Message ready for Send.
func (k *Kind[D]) With(d D) Message

// Message is a bound message value with optional scheduling window before Send.
type Message struct{ /* unexported */ }

// NotBefore returns a copy of m scheduled for delivery no earlier than t.
func (m Message) NotBefore(t time.Time) Message

// NotAfter returns a copy of m that expires and will not be delivered at or after t.
func (m Message) NotAfter(t time.Time) Message

// WithSubject returns a copy of m tagged with an opaque identifier of whom or what the message is about, such as
// a user id (A6, Confab F58). Send stores it in the Record and copies it to every Event of the message; the address
// stays out of Events. It isn't the mail's subject line. Send fails with ErrInvalidSubject for a tag longer than
// MaxSubject (128) bytes or one that isn't printable UTF-8.
func (m Message) WithSubject(id string) Message

const MaxSubject = 128

var ErrInvalidSubject error // errors.Key "errors.messages.invalid_subject", errors.Invalid
```

### Channel rendering rules at `Send` (§4, ADR 0004 F5, ADR 0005)

- `Send` attaches `i18n.WithContext(ctx, tr, tr.Match(to.Locale))` before
  calling any `Spec` function.
- `Spec.Text` is always called.
- When `to.Channel == Email`: `Spec.Subject` is called; `Spec.HTML` is called
  if non-nil (and if the returned `Renderer` is non-nil, its `Render` output
  becomes `Envelope.HTML`); `Spec.Data` is not called (`Envelope.Data` is nil).
- When `to.Channel == SMS`: neither `Spec.Subject`, `Spec.HTML`, nor
  `Spec.Data` is called (`Envelope.Subject` and `Envelope.HTML` are `""`,
  `Envelope.Data` is nil).
- When `to.Channel == Push`: `Spec.Subject` is called (as the push notification
  title); `Spec.Data` is called if non-nil (copied into `Envelope.Data`);
  `Spec.HTML` is not called (`Envelope.HTML` is `""`).

## 5. `messages` — Sending, delivery loop, transports, and recorder

### 5.1 Sending, loop lifecycle, and records

```go
package messages

// Messages renders messages, manages the bbolt outbox and in-memory secret queue, and runs the delivery loop.
type Messages struct{ /* unexported */ }

// Option configures a Messages instance at New.
type Option func(*options)

// New opens or creates the outbox buckets in db, validates cfg and tr, and returns a Messages instance.
// It fails if db is nil or cfg is nil or invalid. A nil tr is allowed: texts are then rendered
// from their keys' English defaults (A4).
// New upgrades an outbox that messages v0.1 or v0.2 wrote to protobuf records in place, and
// fails, changing nothing, on one it can't read or a newer version wrote (A5, ADR 0006).
func New(db *bbolt.DB, cfg Config, tr *i18n.Translator, opts ...Option) (*Messages, error)

// WithTransport registers t as the transport for a single channel (Email, SMS, or Push).
func WithTransport(ch Channel, t Transport) Option

// WithRecorder registers r to receive terminal delivery events and Undeliverable address notifications.
func WithRecorder(r Recorder) Option

// WithLogger sets the slog.Logger used for operational logs (default slog.Default()).
func WithLogger(l *slog.Logger) Option

// WithClock overrides time.Now for NotBefore, NotAfter, claim leases, backoff, and retention pruning.
func WithClock(now func() time.Time) Option

// WithBucket overrides the top-level bbolt bucket name (default "messages").
func WithBucket(name string) Option

// Send validates to and msg, renders msg in to.Locale, stores an ordinary message in bbolt (or queues
// a Secret message in memory), wakes the channel worker, and returns the assigned ID without waiting for delivery.
// It must not be called inside an open write transaction on the outbox's bbolt.DB.
func (m *Messages) Send(ctx context.Context, to Recipient, msg Message) (ID, error)

// Deliver checks and renders msg as Send does, gives it to the channel's transport once, now, and returns what the
// transport said, marks included. Nothing is stored: no ID, Record, retry or Event. A refusal before sending that
// repeating can't change is Permanent (A10).
func (m *Messages) Deliver(ctx context.Context, to Recipient, msg Message) error

// Each calls Send for each recipient in recipients in order, returning all assigned IDs and errors.Join of any failures (ADR 0005).
func (m *Messages) Each(ctx context.Context, recipients []Recipient, msg Message) ([]ID, error)

// Cancel withdraws a Queued message that is not currently claimed in flight, deleting its stored body;
// it returns ErrNotFound if id is unknown or ErrNotQueued if the message is in flight or past Queued.
func (m *Messages) Cancel(ctx context.Context, id ID) error

// Run runs per-channel worker loops until ctx is cancelled, waits up to the attempt timeout for in-flight
// deliveries to finish, marks remaining queued Secret messages as Lost, and returns nil (or ErrAlreadyRunning on a second call).
func (m *Messages) Run(ctx context.Context) error

// Flush synchronously claims and delivers every currently due message across all channels and prunes expired records.
func (m *Messages) Flush(ctx context.Context) error

// Record returns the current delivery metadata for id without its body or recipient address, or ErrNotFound.
func (m *Messages) Record(ctx context.Context, id ID) (Record, error)

// Erase removes every message tagged with subject (Message.WithSubject), whatever became of it, and
// returns how many: for when the app forgets somebody. With the Record goes the stored body, which holds
// the address, the name and the text while a message is waiting; after that only the Record is left, and
// the tag is all in it that leads to a person. So a message sent without a tag isn't found: nothing says
// whose it is.
//
// A message that is waiting is never sent. One that is being sent at this moment may still arrive, and
// isn't tried again. Record and Cancel answer ErrNotFound for all of them, and the Recorder is told of
// none, so that nothing about the subject is written anew: only the Event of a message that ended just
// before Erase may still be on its way. A message sent while Erase runs may stay, so stop sending to the
// subject first.
//
// It deletes a few hundred records to a transaction, so that sending goes on beside it. When ctx ends it
// returns ctx's error and how many were erased until then. Call it again, then or at any time: what is
// gone is gone. An empty subject, or one that WithSubject wouldn't take, is ErrInvalidSubject.
//
// As with every deletion, bbolt keeps the bytes in free pages until it writes over them: Compact leaves
// them behind. It must not be called inside an open write transaction on the outbox's bbolt.DB.
func (m *Messages) Erase(ctx context.Context, subject string) (int, error)

// Compact compacts the outbox bbolt file into dstPath using bbolt.Compact to reclaim freed pages containing deleted ordinary message bodies (ADR 0003).
func (m *Messages) Compact(dst *bbolt.DB) error

// State is the lifecycle status of a message in the outbox or in-memory secret queue.
type State string

const (
	Queued    State = "queued"    // Waiting for its first attempt or next retry backoff.
	Sent      State = "sent"      // Delivered to the transport without error.
	Failed    State = "failed"    // Stopped by a Permanent/Undeliverable error, retry limits, or unreadable record.
	Expired   State = "expired"   // Reached NotAfter before delivery could succeed.
	Cancelled State = "cancelled" // Withdrawn by Cancel before delivery.
	Lost      State = "lost"      // A Secret message still queued in memory when Run stopped.
)

// Record reports what became of a message without exposing its body or recipient address.
type Record struct {
	ID       ID        // Message identifier returned by Send.
	Kind     string    // Spec.Key of the message kind.
	Channel  Channel   // Single channel (Email, SMS, or Push).
	State    State     // Current lifecycle state.
	Attempts int       // Number of delivery attempts started so far.
	Created  time.Time // Clock time when Send accepted the message.
	Updated  time.Time // Clock time of the most recent claim or state transition.
	Subject  string    // The sender's opaque tag from Message.WithSubject (who the message is about), or "". Not the mail subject line (A6).
	Reason   Reason    // Why a Failed message failed, or "": it hasn't failed, or a version of messages without this field stopped it (A12).
}

// Reason is why a message is Failed: ReasonUndeliverable, ReasonPermanent, ReasonRetryLimit or
// ReasonCorrupt. After the first two the provider has refused the message for good, and sending the
// same again is for nothing. ReasonRetryLimit is a fault that lasted longer than messages.retry allows,
// as is the state Expired of a message with Attempts: a new message may arrive.
//
// It is never what the transport said, which may hold the address (A12).
type Reason string
```

### 5.2 Transports and error classification

```go
package messages

// Transport delivers a single rendered Envelope on its channel. One that panics in the delivery loop is
// logged, without what it said, and the message is tried again as after any other fault. In
// Messages.Deliver a panic is the caller's.
type Transport interface {
	Deliver(ctx context.Context, e Envelope) error
}

// TransportFunc adapts a function to the Transport interface.
type TransportFunc func(ctx context.Context, e Envelope) error

// Deliver calls f(ctx, e).
func (f TransportFunc) Deliver(ctx context.Context, e Envelope) error

// Envelope is a rendered message handed to Transport.Deliver.
type Envelope struct {
	ID        ID                // Stable across attempts; idempotency key for SMS providers.
	MessageID string            // For Email: "<id@domain>", fixed at Send; "" for SMS and Push.
	Kind      string            // Spec.Key.
	From      Sender            // Fixed at Send for Email; zero value for SMS and Push.
	To        Recipient         // Recipient channel, address, display name, and locale.
	Subject   string            // Email subject or Push notification title; "" for SMS.
	Text      string            // Plain text body (SMS content, Email text/plain part, Push body).
	HTML      string            // Email text/html part; "" when the kind has none or channel is not Email.
	Data      map[string]string // Push key-value payload; nil when the kind has none or channel is not Push (ADR 0005).
	NotAfter  time.Time         // Delivery deadline (used by Push transports to compute TTL; zero when unset).
	Attempt   int               // 1-based attempt counter (1 on the first try).
}

// Permanent wraps err to mark a failure that retrying cannot fix (e.g. bad credentials or payload over provider limit); returns nil if err is nil.
func Permanent(err error) error

// Undeliverable wraps err to mark a recipient address or token that is permanently gone or invalid; it is also permanent, and returns nil if err is nil.
func Undeliverable(err error) error

// RetryAfter wraps err to request that the next retry wait at least d (e.g. HTTP 429 or 503 Retry-After); returns nil if err is nil.
func RetryAfter(d time.Duration, err error) error

// IsPermanent reports whether err's tree contains a Permanent or Undeliverable marker.
func IsPermanent(err error) bool

// IsUndeliverable reports whether err's tree contains an Undeliverable marker.
func IsUndeliverable(err error) bool

// RetryDelay returns the duration from a RetryAfter marker in err's tree and true, or (0, false) if none is present.
func RetryDelay(err error) (time.Duration, bool)
```

#### 5.2.1 `messages/smtp`

```go
package smtp // import "github.com/epistemer/messages/smtp"

// TLSMode selects the transport encryption mode for SMTP connections.
type TLSMode string

const (
	TLSStartTLS TLSMode = "starttls" // Connect and upgrade with STARTTLS (default; fails permanently if server omits STARTTLS).
	TLSImplicit TLSMode = "implicit" // Connect over implicit TLS (SMTPS, typically port 465).
	TLSNone     TLSMode = "none"     // Cleartext; allowed only to a loopback host and only with empty credentials.
)

// Config is the getter interface read by the SMTP transport (§8).
type Config interface {
	MessagesSMTPHost() string
	MessagesSMTPPort() int
	MessagesSMTPUsername() string
	MessagesSMTPPassword() cfgx.Secret
	MessagesSMTPTLS() TLSMode
	MessagesSMTPTimeout() time.Duration
}

// Option configures an SMTP Transport.
type Option func(*options)

// WithTLSConfig overrides the base *tls.Config (used in tests for custom RootCAs; ServerName defaults to Host).
func WithTLSConfig(c *tls.Config) Option

// Transport delivers Email envelopes over SMTP using the standard library (ADR 0002).
type Transport struct{ /* unexported */ }

// New validates cfg (refusing non-loopback TLSNone or credentials with TLSNone) and returns an SMTP Transport.
func New(cfg Config, opts ...Option) (*Transport, error)

// Deliver serializes e as RFC 5322 (text/plain or multipart/alternative with quoted-printable UTF-8 parts and
// RFC 2047 headers) and sends it over SMTP, mapping 550/551/553 recipient rejections to messages.Undeliverable,
// other 5xx/auth/STARTTLS failures to messages.Permanent, and 4xx/network errors to temporary errors.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error
```

#### 5.2.2 `messages/dir`

```go
package dir // import "github.com/epistemer/messages/dir"

// Config is the getter interface read by the development directory transport (§8).
type Config interface {
	MessagesDirPath() string
}

// Option configures a directory Transport.
type Option func(*options)

// WithLogger sets the logger used to emit the startup warning naming the directory path.
func WithLogger(l *slog.Logger) Option

// Transport writes each delivered envelope atomically to a 0600 file named <id>.eml (Email),
// <id>.txt (SMS), or <id>.json (Push) inside MessagesDirPath(). An Email also gets <id>.txt: a
// short header (To, Subject, Kind, Id), a blank line, and the message's text exactly as sent,
// because the .eml is quoted-printable and a link copied out of it does not work (A7).
type Transport struct{ /* unexported */ }

// New validates cfg (refusing an empty path), logs a warning that development files in path may hold secret codes, and returns a Transport.
func New(cfg Config, opts ...Option) (*Transport, error)

// Deliver creates the directory with mode 0700 if needed and writes the envelope atomically via a 0600 temporary file and rename.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error
```

#### 5.2.3 `messages/webpush`

```go
package webpush // import "github.com/epistemer/messages/webpush"

// Config is the getter interface for Web Push VAPID delivery (ADR 0005).
type Config interface {
	MessagesWebPushVAPIDPublicKey() string
	MessagesWebPushVAPIDPrivateKey() cfgx.Secret
	MessagesWebPushSubscriber() string // mailto: or https: contact URI for VAPID sub claim.
}

// Subscription is the client's W3C Push API subscription JSON marshaled into Recipient.Address.
type Subscription struct {
	Endpoint string            `json:"endpoint"`
	Keys     SubscriptionKeys  `json:"keys"`
}

// SubscriptionKeys holds the client's P-256 ECDH public key (p256dh) and 16-byte authentication secret (auth), base64url-encoded.
type SubscriptionKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// Option configures a Web Push Transport.
type Option func(*options)

// WithHTTPClient overrides the *http.Client used to POST encrypted payloads to push endpoints.
func WithHTTPClient(c *http.Client) Option

// Transport delivers Push envelopes over Web Push (RFC 8030) with RFC 8291 (aes128gcm) payload encryption and RFC 8292 (VAPID) ES256 authentication.
type Transport struct{ /* unexported */ }

// New parses and validates the VAPID key pair and subscriber URI in cfg and returns a Web Push Transport.
func New(cfg Config, opts ...Option) (*Transport, error)

// Deliver parses e.To.Address as a JSON Subscription, encrypts the JSON payload {"title": e.Subject, "body": e.Text, "data": e.Data}
// (refusing payloads over 4096 bytes as messages.Permanent), signs the VAPID Authorization header, and POSTs to Endpoint,
// mapping 404/410 to messages.Undeliverable, 429/503 (with Retry-After) to messages.RetryAfter, other 4xx to messages.Permanent, and 5xx/network errors to temporary errors.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error
```

#### 5.2.4 `messages/fcm` (A11)

```go
package fcm // import "github.com/epistemer/messages/fcm"

// ErrKey is a key that isn't the key file of a Firebase service account. It is public, for
// the page where somebody types one.
var ErrKey = errors.Key("errors.messages.fcm.key", "this isn't the key file of a Firebase service account", errors.Invalid)

// Config is the getter interface for delivery through Firebase.
type Config interface {
	MessagesFCMKey() cfgx.Secret // the key file (JSON) of a Firebase service account, whole
}

// Option configures a Transport.
type Option func(*Transport)

// WithHTTPClient overrides the *http.Client that calls Google.
func WithHTTPClient(c *http.Client) Option

// WithKey reads the key from somewhere else than cfg, which may be nil then: a store where
// people change it while the app runs. It is called for each message. While it gives an
// error, or a key that is empty or wrong, messages wait and are tried again: none that
// begins after a key was replaced uses the old one, also where the new one is no key (ErrKey).
func WithKey(key func(ctx context.Context) (cfgx.Secret, error)) Option

// Transport delivers Push envelopes through Firebase Cloud Messaging to Android and iOS
// apps. Recipient.Address is the registration token that Firebase gave the app.
type Transport struct{ /* unexported */ }

// New returns a Transport with the key in cfg, which it checks, or with that of WithKey.
func New(cfg Config, opts ...Option) (*Transport, error)

// CheckKey says whether key is the key file of a service account (ErrKey). It asks Google
// nothing, so a key that was taken back passes.
func CheckKey(key cfgx.Secret) error

func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error
```

What Firebase answers: `UNREGISTERED`, or a 400 that names the token, is
`Undeliverable`; any other 400 is `Permanent`; 429 and 503 are `RetryAfter`, a minute
where no time is named; a refused key (401, 403, another 404) is a plain error, so messages
wait until somebody mends it. The messages of one key share its access token: one request
gets it, in 10 seconds at most, and each message that waits for it leaves when its own
context ends. More than 4096 bytes of title, body and data never leave.

### 5.3 Recorder

```go
package messages

// Recorder receives terminal state transitions from the delivery loop outside any bbolt transaction.
// One that panics is logged, and isn't told of that transition again.
type Recorder interface {
	Record(ctx context.Context, e Event)
}

// RecorderFunc adapts a function to the Recorder interface.
type RecorderFunc func(ctx context.Context, e Event)

// Record calls f(ctx, e).
func (f RecorderFunc) Record(ctx context.Context, e Event)

// Event describes a terminal state transition of a message.
type Event struct {
	At      time.Time // Clock time of the transition.
	ID      ID        // Message ID.
	Kind    string    // Spec.Key.
	Channel Channel   // Delivery channel.
	State   State     // Sent, Failed, Expired, Cancelled, or Lost.
	Address string    // Full recipient address ONLY when Reason == ReasonUndeliverable; otherwise "".
	Subject string    // The message's WithSubject tag, or "" (A6; "" too for a record too damaged to decode).
	Reason  string    // Fixed reason token (ReasonUndeliverable, ReasonPermanent, ReasonRetryLimit, ReasonCorrupt, or ""); never raw transport error text.
}

// The reasons of a Failed message. They have no type of their own, so they are compared with
// Event.Reason, a string, as well as with Record.Reason, a Reason.
const (
	ReasonUndeliverable = "undeliverable"        // Transport marked the address or token Undeliverable.
	ReasonPermanent     = "permanent"            // Transport returned a Permanent error.
	ReasonRetryLimit    = "retry_limit_exceeded" // Max attempts or max retry age was exhausted.
	ReasonCorrupt       = "corrupt_record"       // Stored outbox record could not be decoded.
)
```

### 5.4 Errors (`errors.messages.*`)

Every public error is declared at package level with `github.com/epistemer/errors`
(D14) and carries an `errors.Kind`.

| Variable | Key | English text | Kind | Meaning |
|---|---|---|---|---|
| `ErrNotFound` | `errors.messages.not_found` | `message not found` | `errors.NotFound` | `Record` or `Cancel` was given an unknown (or pruned or erased) `ID`. |
| `ErrNotQueued` | `errors.messages.not_queued` | `message is no longer queued` | `errors.Conflict` | `Cancel` was called on a message that is currently claimed in flight or already in a terminal state. |
| `ErrChannelNotAllowed` | `errors.messages.channel_not_allowed` | `channel is not allowed for this message kind` | `errors.Invalid` | `Recipient.Channel` is not a single bit in `Spec.Channels`. |
| `ErrNoTransport` | `errors.messages.no_transport` | `no transport is configured for this channel` | `errors.Unavailable` | `Send` was given a `Recipient.Channel` without a registered `Transport`. |
| `ErrInvalidAddress` | `errors.messages.invalid_address` | `recipient address is not valid` | `errors.Invalid` | `Recipient.Address` is not a bare email address (`Email`), E.164 number (`SMS`), or valid push subscription/token (`Push`). |
| `ErrControlChar` | `errors.messages.control_char` | `message header contains a control character` | `errors.Invalid` | Address, display name, or rendered subject contains `\r`, `\n`, or a byte `< 0x20` or `0x7f`. |
| `ErrMissingDeadline` | `errors.messages.missing_deadline` | `secret message requires an expiry time` | `errors.Invalid` | `Send` was called with a `Secret` kind whose `NotAfter` is zero. |
| `ErrInvalidWindow` | `errors.messages.invalid_window` | `message delivery window is not valid` | `errors.Invalid` | `NotAfter` is already past (`<= now`) or not after `NotBefore` (`<= NotBefore`). |
| `ErrTooLarge` | `errors.messages.too_large` | `message exceeds the maximum size` | `errors.Invalid` | Rendered envelope exceeds `MessagesMaxSize()`. |
| `ErrRender` | `errors.messages.render_failed` | `message could not be rendered` | `errors.Internal` | HTML `Renderer.Render` returned an error or produced zero bytes (wraps the cause via `ErrRender.Wrap(err)`). |
| `ErrDuplicateKind` | `errors.messages.duplicate_kind` | `message kind key is already registered` | `errors.Conflict` | Two distinct `*Kind` declarations with the same `Spec.Key` were sent through the same `Messages`. |
| `ErrAlreadyRunning` | `errors.messages.already_running` | `delivery loop is already running` | `errors.Conflict` | `Run` was called a second time on the same `Messages`. |

## 6. Language and HTML email layout

```go
package messages

// EmailLayout returns a Renderer that wraps an email's heading, body text, and optional monospace highlight
// (such as a sign-in code or action URL, always wrapped in <div dir="ltr">) in a minimal inline-styled HTML document
// whose <html lang dir> and <body dir> attributes follow i18n.Code(ctx).RTL.
// When appTitle is non-nil, appTitle.T(ctx) is rendered in the header brand line; when nil, the brand line is omitted (ADR 0004 F4).
func EmailLayout(appTitle i18n.Ter, heading, body, highlight string) Renderer
```

## 7. `messages/messagestest` — Testing

```go
package messagestest // import "github.com/epistemer/messages/messagestest"

// Outbox is a thread-safe in-memory Transport that records delivered envelopes for tests.
type Outbox struct{ /* unexported */ }

// New returns an empty test Outbox.
func New() *Outbox

// Deliver records e (or returns and consumes the error queued by Fail).
func (o *Outbox) Deliver(ctx context.Context, e messages.Envelope) error

// Sent returns a copy of all envelopes successfully delivered to o in delivery order.
func (o *Outbox) Sent() []messages.Envelope

// Fail configures o so that subsequent Deliver calls fail with err (pass nil to clear).
func (o *Outbox) Fail(err error)

// Flush calls m.Flush(t.Context()) and fails t with t.Fatal if Flush returns an error.
func Flush(t testing.TB, m *messages.Messages)

// AssertSent fails t unless at least one envelope with Kind == kind and To.Address == to was delivered to o,
// and returns the most recently delivered matching envelope.
func AssertSent(t testing.TB, o *Outbox, kind, to string) messages.Envelope

// Clock is a thread-safe deterministic clock for testing NotBefore, NotAfter, claim leases, backoff, and retention.
type Clock struct{ /* unexported */ }

// NewClock returns a Clock initialized to t.
func NewClock(t time.Time) *Clock

// Now returns the clock's current time (pass c.Now to messages.WithClock).
func (c *Clock) Now() time.Time

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration)
```

## 8. Configuration, `messages/messagesschema`, and `messages/wire`

### 8.1 Core `messages.Config` and `messages/wire`

```go
package messages

// EmailTransport names the configured email transport in messages.email.transport.
type EmailTransport string

const (
	EmailTransportSMTP EmailTransport = "smtp" // Deliver email via messages/smtp.
	EmailTransportDir  EmailTransport = "dir"  // Deliver email as .eml files via messages/dir.
)

// Config is the getter interface read by messages.New.
type Config interface {
	MessagesRetryAttempts() int
	MessagesRetryMaxAge() time.Duration
	MessagesAttemptTimeout() time.Duration // Per-attempt timeout and claim lease duration (ADR 0003).
	MessagesRetention() time.Duration
	MessagesMaxSize() int
	MessagesEmailFromAddress() string
	MessagesEmailFromName() string
	MessagesEmailDomain() string // Domain for Message-ID "<id@domain>"; defaults to FromAddress's domain when empty.
}
```

```go
package wire // import "github.com/epistemer/messages/wire"

// EmailConfig combines the email transport selector with smtp.Config and dir.Config.
type EmailConfig interface {
	MessagesEmailTransport() messages.EmailTransport
	smtp.Config
	dir.Config
}

// NewEmailTransport constructs either an *smtp.Transport or a *dir.Transport according to cfg.MessagesEmailTransport(),
// failing with an error if the setting is empty or unknown.
func NewEmailTransport(cfg EmailConfig, logger *slog.Logger) (messages.Transport, error)
```

### 8.2 `messages/messagesschema`

`messagesschema` is a nested module (`github.com/epistemer/messages/messagesschema`)
so `messages` never imports `cfgx/dsl`. Every group is pinned with `GoName` so
generated getter names never depend on the app's `App.Initialisms`.

```go
package messagesschema // import "github.com/epistemer/messages/messagesschema"

// Group returns the top-level "messages" cfgx group (GoName "Messages") containing core retry/retention/size keys,
// the "email" subgroup, and any optional transport subgroups (such as SMTP(), Dir(), WebPush()).
func Group(members ...dsl.Member) *dsl.GroupDef

// SMTP returns the "smtp" subgroup (GoName "SMTP", nested under "messages") for messages/smtp.Config.
func SMTP() *dsl.GroupDef

// Dir returns the "dir" subgroup (GoName "Dir", nested under "messages") for messages/dir.Config.
func Dir() *dsl.GroupDef

// WebPush returns the "webpush" subgroup (GoName "WebPush", nested under "messages") for messages/webpush.Config.
func WebPush() *dsl.GroupDef

// FCM returns the "fcm" subgroup (GoName "FCM", nested under "messages") for messages/fcm.Config.
func FCM() *dsl.GroupDef
```

| Group (`GoName`) | Key | Type & modifiers | Default | Generated getter |
|---|---|---|---|---|
| `messages` (`Messages`) | `retry.attempts` | `Int`, `Min(1)`, `Max(20)` | `5` | `MessagesRetryAttempts() int` |
| | `retry.max_age` | `Duration`, `Min(time.Minute)` | `24h` | `MessagesRetryMaxAge() time.Duration` |
| | `attempt_timeout` | `Duration`, `Min(time.Second)`, `Max(5*time.Minute)` | `30s` | `MessagesAttemptTimeout() time.Duration` |
| | `retention` | `Duration`, `Min(time.Minute)` | `168h` (7d) | `MessagesRetention() time.Duration` |
| | `max_size` | `Int`, `Min(1024)` | `262144` (256 KiB) | `MessagesMaxSize() int` |
| `messages.email` (`Email`) | `transport` | `Enum(EmailTransportSMTP, EmailTransportDir)`, `Required()` | none | `MessagesEmailTransport() messages.EmailTransport` |
| | `from.address` | `String`, `Required()` | none | `MessagesEmailFromAddress() string` |
| | `from.name` | `String`, `Mutable()` | `""` | `MessagesEmailFromName() string` |
| | `domain` | `String` | `""` (uses `from.address` domain) | `MessagesEmailDomain() string` |
| `messages.smtp` (`SMTP`) | `host` | `String` | `"localhost"` | `MessagesSMTPHost() string` |
| | `port` | `Int`, `Range(1, 65535)` | `587` | `MessagesSMTPPort() int` |
| | `username` | `String` | `""` | `MessagesSMTPUsername() string` |
| | `password` | `Secret` | unset | `MessagesSMTPPassword() cfgx.Secret` |
| | `tls` | `Enum(TLSStartTLS, TLSImplicit, TLSNone)` (`GoName("TLS")`) | `TLSStartTLS` | `MessagesSMTPTLS() smtp.TLSMode` |
| | `timeout` | `Duration`, `Min(time.Second)` | `10s` | `MessagesSMTPTimeout() time.Duration` |
| `messages.dir` (`Dir`) | `path` | `Path` | `""` | `MessagesDirPath() string` |
| `messages.webpush` (`WebPush`) | `vapid_public_key` | `String` (`GoName("VAPIDPublicKey")`), not required since A6 | `""` | `MessagesWebPushVAPIDPublicKey() string` |
| | `vapid_private_key` | `Secret` (`GoName("VAPIDPrivateKey")`), not required since A6 | none | `MessagesWebPushVAPIDPrivateKey() cfgx.Secret` |
| | `subscriber` | `String`, not required since A6 | `""` | `MessagesWebPushSubscriber() string` |
| `messages.fcm` (`FCM`, A11) | `key` | `Secret`, not required | none | `MessagesFCMKey() cfgx.Secret` |

## 9. `messages/authmessages` — `auth.Sender` implementation

```go
package authmessages // import "github.com/epistemer/messages/authmessages"

// Links builds the application URLs for auth messages that carry a token.
// Either function may be nil if the app does not use that flow yet; sending that kind then returns ErrMissingLinkBuilder (ADR 0004 F1).
type Links struct {
	Recovery   func(ctx context.Context, token string) (string, error)
	Invitation func(ctx context.Context, token string) (string, error)
}

// Locale looks up a user's preferred BCP 47 locale tag; returning "" falls back to i18n.Code(ctx).Code, then the translator's default locale (ADR 0004 F2).
type Locale func(ctx context.Context, u auth.UserID) (string, error)

// Option configures an auth.Sender at New.
type Option func(*options)

// WithLocale configures the user locale lookup function (not called when auth.Message.User == "").
func WithLocale(l Locale) Option

// WithTitle sets the app's brand title (such as a white-label branding.title key) rendered in the HTML email header; when omitted, the header brand line is omitted (ADR 0004 F4).
func WithTitle(t i18n.Ter) Option

// WithDeliver makes the Sender deliver at once with Messages.Deliver and return the transport's answer, for a
// Sender used inside a job. Off by default. Never for sign-in or recovery pages, or any other auth that answers the
// public: the wait and the error would tell a stranger which addresses have an account (A10).
func WithDeliver() Option

// New returns an auth.Sender that renders and queues auth's eight message kinds through m.
// It fails with an error if m is nil. From A6 (v0.2.0), Send tags the message with auth.Message.User through
// Message.WithSubject, so Record.Subject and every Event.Subject name the user; a user id that fails the tag's
// rules (longer than MaxSubject bytes, not printable) sends untagged, so the code or link still arrives.
func New(m *messages.Messages, links Links, opts ...Option) (auth.Sender, error)

// ErrMissingLinkBuilder is returned by Sender.Send when auth requests MsgRecoveryLink or MsgInvitation and the corresponding Links function is nil.
var ErrMissingLinkBuilder = errors.Key("errors.messages.auth_missing_link_builder", "link builder is not configured for this authentication message", errors.Internal)
```

### Declared kinds and `i18n.Key` identifiers in `authmessages`

All eight kinds support `messages.Email | messages.SMS` (ADR 0004 F5). Secret
kinds set `NotAfter(am.Expires)`; notice kinds have `Secret: false` and no
`NotAfter`, persisting in the `bbolt` outbox.

| `auth.MessageKind` | `Spec.Key` | `Secret` | Subject `i18n.Key` | Text `i18n.Key` |
|---|---|---|---|---|
| `auth.MsgSignInCode` | `"auth.sign_in_code"` | `true` | `messages.auth.sign_in_code.subject` | `messages.auth.sign_in_code.text` (`%s` code) |
| `auth.MsgRecoveryCode` | `"auth.recovery_code"` | `true` | `messages.auth.recovery_code.subject` | `messages.auth.recovery_code.text` (`%s` code) |
| `auth.MsgRecoveryLink` | `"auth.recovery_link"` | `true` | `messages.auth.recovery_link.subject` | `messages.auth.recovery_link.text` (`%s` URL) |
| `auth.MsgInvitation` | `"auth.invitation"` | `true` | `messages.auth.invitation.subject` | `messages.auth.invitation.text` (`%s` URL) |
| `auth.MsgPasswordChanged` | `"auth.password_changed"` | `false` | `messages.auth.password_changed.subject` | `messages.auth.password_changed.text` |
| `auth.MsgNewDevice` | `"auth.new_device"` | `false` | `messages.auth.new_device.subject` | `messages.auth.new_device.text` |
| `auth.MsgFactorAdded` | `"auth.factor_added"` | `false` | `messages.auth.factor_added.subject` | `messages.auth.factor_added.text` |
| `auth.MsgFactorRemoved` | `"auth.factor_removed"` | `false` | `messages.auth.factor_removed.subject` | `messages.auth.factor_removed.text` |

## 9a. `messages/inbox` — In-app inbox (amendment A8)

Added 2026-12-11 under neozp D19, [ADR 0008](adr/0008-inbox.md).

```go
package inbox // github.com/epistemer/messages/inbox

var Schema string // the table inbox and its indexes, for one of the app's migrations

type Receiver struct{ Type, ID string } // non-empty, at most 200 bytes, no control character

type Spec[D any] struct {
	Key      string                                // permanent, unique; Declare panics on a repeat
	Title    func(ctx context.Context, d D) string // required
	Text     func(ctx context.Context, d D) string // optional
	Link     func(ctx context.Context, d D) string // optional
	Also     func(d D) messages.Message            // optional; with Channels only
	Channels messages.Channel                      // Email | SMS | Push; with Also only
}

func Declare[D any](spec Spec[D]) *Kind[D]
func (k *Kind[D]) Key() string
func (k *Kind[D]) With(d D) Notice // D is stored as JSON

type Entry struct {
	ID                int64
	Kind              string
	Title, Text, Link string    // rendered with the lister's context
	At, ReadAt        time.Time // ReadAt is zero while unread
	Err               error     // ErrUnknownKind, a decoding error or a panic in the kind's functions; texts empty
}
func (e Entry) Read() bool

func New(opts ...Option) *Box
func WithClock(now func() time.Time) Option
func WithLogger(l *slog.Logger) Option // where a kind that panics is logged; slog.Default() without it (A14)

func (b *Box) Put(ctx context.Context, tx pgx.Tx, to Receiver, n Notice) (int64, error)
func (b *Box) List(ctx context.Context, q Querier, to Receiver, before int64, limit int) ([]Entry, error)
func (b *Box) ListUnread(ctx context.Context, q Querier, to Receiver, before int64, limit int) ([]Entry, error) // A9
func (b *Box) Unread(ctx context.Context, q Querier, to Receiver) (int, error)
func (b *Box) MarkRead(ctx context.Context, q Querier, to Receiver, id int64) error
func (b *Box) MarkAllRead(ctx context.Context, q Querier, to Receiver) (int64, error)
func (b *Box) Erase(ctx context.Context, q Querier, to Receiver) (int64, error)

type Send func(ctx context.Context, to Receiver, ch messages.Channel, m messages.Message) error
func (b *Box) Relay(ctx context.Context, db Beginner, limit int, send Send) (int, error)

var ErrReceiver, ErrNotice, ErrNotFound, ErrUnknownKind error
const DefaultLimit, MaxLimit = 50, 500
```

Rules:

1. `Put` writes in the caller's transaction; a rollback leaves no notice.
2. `List` returns the receiver's notices newest first, after the id `before`
   (from the newest when `before <= 0`), at most `limit` (50 for `<= 0`,
   capped at 500). Each is rendered with `ctx`, so in the lister's language.
   A notice that can't be rendered carries `Err` and doesn't fail the list.
   `ListUnread` (A9) is the same with only the notices not marked read: the
   query leaves the read ones out, so a page is full while enough unread
   notices are left, and marking notices read between two pages, the one
   `before` names too, neither repeats nor skips another.
3. `MarkRead` keeps the first read time and returns `ErrNotFound` for an id
   the receiver doesn't hold. `MarkAllRead` and `Erase` return how many rows
   they changed.
4. `Relay` hands each committed notice whose kind has `Also` to `send` once
   per channel left, in id order, starting after the last notice the Box's
   previous call looked at and going round to the oldest again (inbox
   v0.1.1), so notices that keep failing never keep newer ones waiting; one
   notice per transaction under
   `for update skip locked`; a channel is cleared when `send` returns nil. At
   least once: a channel can be handed over again if the process stops between
   `send` and the commit. Failed channels stay; their errors are joined.
5. A panic in a kind's functions, in the message that `Also` makes, or in `send`
   is an error of that one notice (A14): `Entry.Err` in the lists, and in `Relay` one
   of the joined errors, with the notice kept and tried once a round as any that fails.
   The log has the kind's key, the notice's id and the stack, once for each
   place (texts, `Also`, `send`) of a kind and `Box`. Neither has what the panic said, only its
   type, unless the Go runtime said it: an app's words may hold the notice.

## 10. Out of v0.1

- Attachments.
- Bulk and marketing email.
- Inbound mail and bounce webhooks.
- DKIM signing (the relay's responsibility).
- Templates edited in the app beyond their `i18n` texts.
- More than one process opening the outbox `bbolt` file (neozp D3).
- Push collapse keys, device token storage in `messages`, or a transport to APNs
  itself (ADR 0005; `messages/fcm` reaches iOS through Firebase).

## 11. Open points before the lock

1. ****Decided (default, 2026-11-29)** — Module boundary for `messages/webpush` (nested Go module vs subpackage of root module):**
   ADR 0005 §7 specifies `messages/webpush` *"as a nested module
   `messages/webpush`"*, implemented on the Go standard library's `crypto` and
   `net/http`. If it uses only the standard library (and `cfgx.Secret`, which
   the root module already imports for `messages/smtp`), it adds zero external
   dependencies.
   - *Default, taken:* Keep `messages/webpush` as a nested module
     (`github.com/epistemer/messages/webpush`) as ADR 0005 §7 states, so any
     future vendor helper or Web Push crypto dependency stays isolated from the
     root module.
2. ****Decided (default, 2026-11-29)** — `Each` signature and placement (method on `*Messages` vs package-level function, and partial-failure behavior):**
   ADR 0005 §2 mentions `messages.Each(recipients, ...)` for sending a message
   to several devices of one user.
   - *Default, taken:* Export `func (m *Messages) Each(ctx context.Context,
     recipients []Recipient, msg Message) ([]ID, error)` on `*Messages`, calling
     `m.Send` for each recipient in order, appending each returned `ID` (or `""`
     for a failed slot so indices match `recipients`), and returning
     `errors.Join` of any errors so one bad device token never aborts delivery
     to the user's remaining devices.
3. ****Decided (default, 2026-11-29)** — `messages/webpush` subscription format in `Recipient.Address` and `Config` keys:**
   Brief §4 and ADR 0005 say `Recipient.Address` holds a device's *"token or
   subscription endpoint"*, while Web Push (RFC 8291) requires the client's
   `endpoint`, `keys.p256dh`, and `keys.auth` to encrypt the payload, plus the
   sender's VAPID key pair and subscriber contact URI (RFC 8292), which brief
   §8 does not yet list in the configuration table.
   - *Default, taken:* For `messages/webpush`, `Recipient.Address` is the
     W3C PushSubscription JSON (`{"endpoint":"...","keys":{"p256dh":"...","auth":"..."}}`,
     unmarshaled into `webpush.Subscription`), `Envelope.NotAfter` sets the
     HTTP `TTL` header (default 24h when zero), and `messagesschema.WebPush()`
     adds `messages.webpush.{vapid_public_key,vapid_private_key,subscriber}` as
     in §5.2.3 and §8.2.
4. ****Decided (default, 2026-11-29)** — `messages/dir` file format for `Push` envelopes:**
   Brief §5.2 specifies `.eml` for `Email` and `.txt` for `SMS` in
   `messages/dir`, written before `Push` joined v0.1 in ADR 0005.
   - *Default, taken:* `messages/dir` writes `Push` envelopes as `<id>.json`
     (mode `0600`, atomic rename) containing `{id, kind, to, subject, text,
     data, not_after}`, and `messages/dir` can be registered for `Email`,
     `SMS`, and `Push`.
5. ****Decided (default, 2026-11-29)** — Core `Config` getter for email sender (`From`) and `AttemptTimeout`:**
   Brief §5.3 and ADR 0003 Consequences §3 note that the core loop requires an
   attempt timeout (`attempt_timeout`), and brief §5.2 fixes `Envelope.From`
   and `Envelope.MessageID` (`<id@domain>`) at `Send` time from the
   `messages.email` group (§8).
   - *Default, taken:* Include `MessagesAttemptTimeout() time.Duration`
     (`messages.attempt_timeout`, default `30s`) and the three `messages.email`
     sender getters (`MessagesEmailFromAddress`, `MessagesEmailFromName`,
     `MessagesEmailDomain`) in `messages.Config` as in §8.1, while
     `MessagesEmailTransport()` is read by `messages/wire.NewEmailTransport`.
6. ****Decided (default, 2026-11-29)** — `Messages.Compact` signature for reclaiming `bbolt` freelist pages:**
   Brief §5.3 (updated from ADR 0003) states that *"the outbox offers
   `Compact`"*, without giving its Go signature. In `go.etcd.io/bbolt`,
   `bbolt.Compact(dst, src, txMaxSize)` writes a compacted copy into an opened
   destination `*bbolt.DB`.
   - *Default, taken:* `func (m *Messages) Compact(dst *bbolt.DB) error`,
     which runs `bbolt.Compact(dst, m.db, 0)` while coordinating with the loop.
7. ****Decided (default, 2026-11-29)** — `EmailLayout` signature and export:**
   Brief §6 specifies that the package offers a minimal email layout with
   inline styles taking `dir` and `lang` from the locale and the app's name as
   an `i18n.Ter`, without giving its Go signature in §4 or §5.
   - *Default, taken:* Export `func EmailLayout(appTitle i18n.Ter, heading,
     body, highlight string) Renderer` in package `messages` (matching Spike S3,
     ADR 0004), and allow `authmessages` to use it with `WithTitle(t i18n.Ter)`.
8. ****Decided (default, 2026-11-29)** — `auth.Message` contextual fields for security notices (ADR 0004 F3):**
   In `github.com/epistemer/auth` v0.3.0, `auth.Message` carries no device
   label, factor label, or `auth.Client`, nor the user's display name.
   - *Default, taken:* Keep `authmessages` v0.1 compatible with `auth` v0.3.0
     using timeless, generic default notice texts (§9), and amend
     `authmessages` to include device/factor labels if `auth` adds `Label` and
     `Client` to `auth.Message`.

## 12. Amendments

| Date | Change |
|---|---|
| 2026-11-29 | Drafted from `docs/brief.md` §§4–10 and ADRs 0002–0005 for M0.5 review and lock. |
| 2026-11-29 | **Locked by epistemer** with the defaults of the eight points in §11. Point 8 stays open on the auth side (a board item): generic notices until `auth.Message` gains `Label` and `Client`. |
| 2026-11-29 | **A1** (built behaviour, no signature change): `Send` also refuses control bytes in the configured email domain (`ErrControlChar`). |
| 2026-11-29 | **A2**: a push address is checked for being non-empty at `Send`; `messages/webpush` parses the subscription JSON at `Deliver` and answers a malformed one with `Undeliverable`, so the app drops it. |
| 2026-11-29 | **A3**: `Compact`'s doc comment names `dst *bbolt.DB`, as its signature does (not `dstPath`). |
| 2026-11-29 | **A4** (epistemer, defaults taken, from Confab F38–F41, v0.2.0): (1) `messages.New` accepts a nil translator and renders the keys' English defaults; (2) `messages.OutboxConfig` (`MessagesOutbox() string`) and `messages.OpenOutbox(cfg) (*bbolt.DB, error)`; (3) `messagesschema` gains the `messages.outbox` path key (default `messages.db`), `messagesschema.Defaults{Transport, FromAddress, FromName, Outbox}`, `messagesschema.GroupWith(Defaults, members...)` and `messagesschema.DirAt(path)`, with `Group` unchanged; a non-zero `Transport` or `FromAddress` makes that key optional; (4) `from.name` stays `Mutable`, and the guide documents what that costs a one-shot command. Additive: no existing signature changes. |
| 2026-11-29 | **A5** (Claude, a clarification; no exported name or signature changes; ADR 0006, v0.3.0): the outbox stores its records and bodies as protobuf (`messages.store.v1`) with a layout version in `meta/version`, as epistemer's rule for binary serialization asks; it stored JSON before. `New` upgrades an outbox that v0.1 or v0.2 wrote in place, in its one transaction, so queued messages keep their attempts, lease, backoff and schedule; it fails, changing nothing, on a value it can't read or a layout a newer version wrote. A stored value that decodes but doesn't fit its key is corrupt (`ReasonCorrupt`, §5.3), as an undecodable one was. Times read back from the outbox are in UTC. |
| 2026-12-02 | **A6** (epistemer, neozp D13–D14, from Confab F58, F60 and F77; ADR 0007; v0.4.0, `messagesschema/v0.3.0`, `webpush/v0.2.0`, `authmessages/v0.2.0`): (1) `Message.WithSubject(id)`, `MaxSubject`, `ErrInvalidSubject`, `Record.Subject` and `Event.Subject`: an opaque tag the sender sets, stored in the record and copied to every Event; `authmessages` sets it to the user id (F58). (2) **`retry.max_age` bounds retries, counted from the first attempt, and never applies to a message nobody has tried** (F60): an outage longer than the age no longer fails what fell due meanwhile, untried; it replaces the rule that measured the age from `max(Send, NotBefore)` (ADR 0003, §6), a stored body without a first-attempt time (written before A6) that already has attempts keeps counting from its first due time. `NotAfter` stays the deadline for a message useless late. (3) The `messages.webpush` keys are no longer `Required()` in `messagesschema`, and `webpush.New` refuses an empty key or subscriber, naming it, so a deployment that sends push fails when it starts (F77). The outbox layout stays 1: `subject` and `first_attempt_at` are new optional protobuf fields, read as empty from an outbox written before. F42 (labels for authmessages' keys) waits for genx, and F64 (`Once`) is left to jobs. |
| 2026-12-05 | **A7** (epistemer, neozp D16, from Confab F81; v0.5.0): `messages/dir` writes, beside each Email's `<id>.eml`, a decoded `<id>.txt` (header `To`, `Subject`, `Kind`, `Id`, a blank line, then the text exactly as sent), so a person can copy a mailed link from it: in the .eml a link is quoted-printable (`?token=3D...`, soft line breaks) and a token copied from it is invalid. The .eml is unchanged, the .txt has mode 0600 like the other files, an SMS keeps its exact-text .txt and nothing else, and a delivery rewrites both files (at-least-once). No exported name or signature changes. Development transport only. |
| 2026-12-11 | **A8** (Claude, additive under neozp D19, from epistemer/neozp#27; [ADR 0008](adr/0008-inbox.md); `inbox/v0.1.0`): a new nested module, `messages/inbox`, an in-app inbox in the app's PostgreSQL (§9a). Nothing in the existing modules changes. epistemer can overturn any part. |
| 2026-12-22 | **A9** (epistemer, from epistemer/messages#26; `inbox/v0.2.0`): `Box.ListUnread(ctx, q, to, before, limit) ([]Entry, error)` lists only the notices not marked read, with `List`'s order, paging, limits, rendering and errors (§9a rule 2). Chosen over an option on `List`, which would change the method's type for whoever keeps it in an interface. Additive: no existing signature and nothing in `Schema` changes. |
| 2026-12-26 | **A10** (`Deliver` and `authmessages.WithDeliver` locked by epistemer; v0.6.0, `authmessages/v0.3.0`): `Messages.Deliver(ctx, to, msg) error` gives a message to its transport once, now, and returns the answer. `Send` returns when a message is queued, so a job whose record must say "sent" or "not sent" couldn't learn it, and a secret message, queued in memory only, was lost with a stop. Rules: (1) the same checks and rendering as `Send`, in one function; (2) nothing stored, no Record, no Event, no retry, for any kind; (3) the transport's error comes back with its marks, and a refusal before sending is `Permanent` when repeating can't change it (every `Invalid` or `Conflict` error of §5.4), while `ErrNoTransport` and `ErrRender` aren't marked; (4) one attempt of `attempt_timeout`, ending no later than `ctx` and `NotAfter`; a `NotBefore` ahead is `ErrInvalidWindow`; (5) each call has a new `Envelope.ID`. `authmessages.WithDeliver()`, off by default, lets auth's messages go this way from inside a job; sign-in and recovery pages must never use it, since the wait would tell a stranger which addresses have an account. Additive: no existing signature changes. |
| 2026-12-28 | **A11** (epistemer; [ADR 0009](adr/0009-fcm.md); `fcm/v0.1.0`, `messagesschema/v0.4.0`): a new nested module, `messages/fcm` (§5.2.4), a `Push` transport to Android and iOS apps through Firebase Cloud Messaging, and `messagesschema.FCM()` with its one key. Additive: nothing in the existing modules changes, and an app that doesn't import it gets no dependency. |
| 2027-01-02 | **A12**, proposed 2027-01-02, for epistemer to lock before the release: `Record.Reason` of the new type `Reason` says why a message is `Failed`, with the values that `Event.Reason` has. An app that learns what became of a message from `Record` couldn't tell an address that the provider refuses for good from a fault that outlasted the retries, and asked again for nothing. Rules: (1) set for `Failed` alone, since every other state says it by itself; (2) never the transport's words, which may hold the address; (3) the outbox's layout stays 1: a new protobuf field, which an older version ignores, and a failed record without it, or with a word that this version doesn't know, reads as `""`; (4) the four constants stay untyped, so `Event.Reason` stays a string and no existing code changes. Additive, but that a `Record` literal without field names no longer compiles. |
| 2027-01-02 | **A13**, proposed 2027-01-02, for epistemer to lock before the release: `Messages.Erase(ctx, subject) (int, error)` removes every message tagged with `subject`, for an app that forgets somebody. Rules: (1) by the tag and not by the address, since a record never holds an address: the stored body, which does, goes when the message ends, and then the tag is what leads to a person. An untagged message isn't found; (2) every state, on disk and in memory; a waiting message is never sent, and one that is being sent may arrive and isn't tried again; (3) no Event, so that no recorder writes of the person anew; (4) at most 500 records to a transaction, `ctx` asked between two, and safe to repeat; (5) `""` is `ErrInvalidSubject`; (6) free pages keep the bytes until `Compact`, as for every deletion (§2 item 3). Additive. |
| 2027-01-02 | **A14**, proposed 2027-01-02, for epistemer to lock before the release: `messages/inbox` recovers a notice that panics (§9a rule 5), and `inbox.WithLogger(l *slog.Logger) Option` says where its stack is logged, as `messages.WithLogger` does for the delivery loop. Without the option the log is `slog.Default()`. A panic ended the program in `Relay`, and failed the whole page in `List` and `ListUnread`. Additive: no existing signature and nothing in `Schema` changes. |
