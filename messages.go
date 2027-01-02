// Package messages provides a unified message declaration model, localized rendering,
// delivery loop, and transport abstractions across email, SMS, and push channels.
package messages // import "github.com/epistemer/messages"

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/epistemer/errors"
)

// ID uniquely identifies a queued or delivered message (128 random bits, 32 lowercase hex characters).
type ID string

// Channel is a bitmask of delivery channels a kind supports, or the single channel of a Recipient.
type Channel int

const (
	Email Channel = 1 << iota // Email delivery (SMTP or development .eml file).
	SMS                       // SMS delivery to an E.164 phone number.
	Push                      // Push notification to a single device token or subscription (ADR 0005).

	allChannels = Email | SMS | Push
)

// String returns "email", "sms", "push", a "|" combination for bitmasks, or "channel(N)".
func (c Channel) String() string {
	if c <= 0 || c&^allChannels != 0 {
		return fmt.Sprintf("channel(%d)", int(c))
	}
	switch c {
	case Email:
		return "email"
	case SMS:
		return "sms"
	case Push:
		return "push"
	}
	var parts []string
	if c&Email != 0 {
		parts = append(parts, "email")
	}
	if c&SMS != 0 {
		parts = append(parts, "sms")
	}
	if c&Push != 0 {
		parts = append(parts, "push")
	}
	return strings.Join(parts, "|")
}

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
func (f RendererFunc) Render(ctx context.Context, w io.Writer) error {
	return f(ctx, w)
}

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

// kindToken is a unique heap object per declared Kind so Send can detect
// duplicate Spec.Key registrations from distinct *Kind pointers.
type kindToken struct {
	key string
}

// Kind is a validated, reusable message declaration for payload type D.
type Kind[D any] struct {
	spec  Spec[D]
	token *kindToken
}

// Declare validates spec and returns a new Kind; it panics if Key is empty, Channels has no valid bits,
// Text is nil, Email or Push is enabled without Subject, HTML is set without Email, or Data is set without Push.
func Declare[D any](spec Spec[D]) *Kind[D] {
	if spec.Key == "" {
		panic("messages: Declare with empty Key")
	}
	if spec.Channels <= 0 || spec.Channels&^allChannels != 0 {
		panic("messages: Declare with invalid Channels")
	}
	if spec.Text == nil {
		panic("messages: Declare with nil Text")
	}
	if spec.Channels&(Email|Push) != 0 && spec.Subject == nil {
		panic("messages: Declare with Email or Push requires Subject")
	}
	if spec.HTML != nil && spec.Channels&Email == 0 {
		panic("messages: Declare with HTML requires Email channel")
	}
	if spec.Data != nil && spec.Channels&Push == 0 {
		panic("messages: Declare with Data requires Push channel")
	}
	return &Kind[D]{
		spec:  spec,
		token: &kindToken{key: spec.Key},
	}
}

// Key returns the permanent key declared in Spec.Key.
func (k *Kind[D]) Key() string {
	return k.spec.Key
}

// With binds payload d to k and returns a Message ready for Send.
func (k *Kind[D]) With(d D) Message {
	return Message{
		key:      k.spec.Key,
		token:    k.token,
		channels: k.spec.Channels,
		secret:   k.spec.Secret,
		render: func(ctx context.Context, ch Channel) (subject, text, html string, data map[string]string, err error) {
			return k.render(ctx, ch, d)
		},
	}
}

func (k *Kind[D]) render(ctx context.Context, ch Channel, d D) (subject, text, html string, data map[string]string, err error) {
	text = k.spec.Text(ctx, d)
	switch ch {
	case Email:
		subject = k.spec.Subject(ctx, d)
		if k.spec.HTML != nil {
			r := k.spec.HTML(ctx, d)
			if r != nil {
				var buf bytes.Buffer
				if rerr := r.Render(ctx, &buf); rerr != nil {
					return "", "", "", nil, ErrRender.Wrap(rerr)
				}
				if buf.Len() == 0 {
					return "", "", "", nil, ErrRender.Wrap(errors.New("messages: HTML renderer wrote zero bytes"))
				}
				html = buf.String()
			}
		}
	case Push:
		subject = k.spec.Subject(ctx, d)
		if k.spec.Data != nil {
			src := k.spec.Data(ctx, d)
			if src != nil {
				data = make(map[string]string, len(src))
				for dk, dv := range src {
					data[dk] = dv
				}
			}
		}
	}
	return subject, text, html, data, nil
}

// Message is a bound message value with optional scheduling window before Send.
type Message struct {
	key       string
	token     *kindToken
	channels  Channel
	secret    bool
	notBefore time.Time
	notAfter  time.Time
	subject   string
	render    func(ctx context.Context, ch Channel) (subject, text, html string, data map[string]string, err error)
}

// NotBefore returns a copy of m scheduled for delivery no earlier than t.
func (m Message) NotBefore(t time.Time) Message {
	m.notBefore = t
	return m
}

// NotAfter returns a copy of m that expires and will not be delivered at or after t.
func (m Message) NotAfter(t time.Time) Message {
	m.notAfter = t
	return m
}

// MaxSubject is the longest Message.WithSubject tag Send accepts, in bytes.
const MaxSubject = 128

// WithSubject returns a copy of m tagged with an opaque identifier of whom or
// what the message is about, such as a user id. Send stores it in the Record
// and copies it to every Event of the message, so an activity page can say
// "sent, to u-ada" without the address, which Events leave out on purpose.
// It isn't the mail's subject line. A tag longer than MaxSubject bytes, or
// one that isn't printable UTF-8, makes Send fail with ErrInvalidSubject.
func (m Message) WithSubject(id string) Message {
	m.subject = id
	return m
}

// Unexported accessors on Message for Send (M2).

func (m Message) kindKey() string               { return m.key }
func (m Message) kindIdentity() *kindToken      { return m.token }
func (m Message) allowedChannels() Channel      { return m.channels }
func (m Message) isSecret() bool                { return m.secret }
func (m Message) scheduledNotBefore() time.Time { return m.notBefore }
func (m Message) scheduledNotAfter() time.Time  { return m.notAfter }
func (m Message) subjectTag() string            { return m.subject }
func (m Message) renderParts(ctx context.Context, ch Channel) (subject, text, html string, data map[string]string, err error) {
	if m.render == nil {
		return "", "", "", nil, nil
	}
	return m.render(ctx, ch)
}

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
	Subject  string    // The sender's opaque tag from Message.WithSubject (who the message is about), or "". Not the mail subject line.
	Reason   Reason    // Why a Failed message failed, or "": it hasn't failed, or a version of messages without this field stopped it.
}

// Reason is why a message is Failed: ReasonUndeliverable, ReasonPermanent, ReasonRetryLimit or
// ReasonCorrupt. After the first two the provider has refused the message for good, and sending the
// same again is for nothing. ReasonRetryLimit is a fault that lasted longer than messages.retry allows,
// as is the state Expired of a message with Attempts: a new message may arrive.
//
// It is never what the transport said, which may hold the address.
type Reason string

// Transport delivers a single rendered Envelope on its channel. One that panics in the delivery loop is
// logged, without what it said, and the message is tried again as after any other fault. In
// Messages.Deliver a panic is the caller's.
type Transport interface {
	Deliver(ctx context.Context, e Envelope) error
}

// TransportFunc adapts a function to the Transport interface.
type TransportFunc func(ctx context.Context, e Envelope) error

// Deliver calls f(ctx, e).
func (f TransportFunc) Deliver(ctx context.Context, e Envelope) error {
	return f(ctx, e)
}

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

type permanentError struct {
	err error
}

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent wraps err to mark a failure that retrying cannot fix (e.g. bad credentials or payload over provider limit); returns nil if err is nil.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err: err}
}

type undeliverableError struct {
	err error
}

func (e undeliverableError) Error() string { return e.err.Error() }
func (e undeliverableError) Unwrap() error { return e.err }

// Undeliverable wraps err to mark a recipient address or token that is permanently gone or invalid; it is also permanent, and returns nil if err is nil.
func Undeliverable(err error) error {
	if err == nil {
		return nil
	}
	return undeliverableError{err: err}
}

type retryAfterError struct {
	d   time.Duration
	err error
}

func (e retryAfterError) Error() string { return e.err.Error() }
func (e retryAfterError) Unwrap() error { return e.err }

// RetryAfter wraps err to request that the next retry wait at least d (e.g. HTTP 429 or 503 Retry-After); returns nil if err is nil.
func RetryAfter(d time.Duration, err error) error {
	if err == nil {
		return nil
	}
	return retryAfterError{d: d, err: err}
}

// IsPermanent reports whether err's tree contains a Permanent or Undeliverable marker.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	var p permanentError
	var u undeliverableError
	return errors.As(err, &p) || errors.As(err, &u)
}

// IsUndeliverable reports whether err's tree contains an Undeliverable marker.
func IsUndeliverable(err error) bool {
	if err == nil {
		return false
	}
	var u undeliverableError
	return errors.As(err, &u)
}

// RetryDelay returns the duration from a RetryAfter marker in err's tree and true, or (0, false) if none is present.
func RetryDelay(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	var ra retryAfterError
	if errors.As(err, &ra) {
		return ra.d, true
	}
	return 0, false
}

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

// Public error values (§2 item 6, §5.4, D14).
var (
	ErrNotFound          = errors.Key("errors.messages.not_found", "message not found", errors.NotFound)
	ErrNotQueued         = errors.Key("errors.messages.not_queued", "message is no longer queued", errors.Conflict)
	ErrChannelNotAllowed = errors.Key("errors.messages.channel_not_allowed", "channel is not allowed for this message kind", errors.Invalid)
	ErrNoTransport       = errors.Key("errors.messages.no_transport", "no transport is configured for this channel", errors.Unavailable)
	ErrInvalidAddress    = errors.Key("errors.messages.invalid_address", "recipient address is not valid", errors.Invalid)
	ErrControlChar       = errors.Key("errors.messages.control_char", "message header contains a control character", errors.Invalid)
	ErrMissingDeadline   = errors.Key("errors.messages.missing_deadline", "secret message requires an expiry time", errors.Invalid)
	ErrInvalidWindow     = errors.Key("errors.messages.invalid_window", "message delivery window is not valid", errors.Invalid)
	ErrInvalidSubject    = errors.Key("errors.messages.invalid_subject", "message subject tag is not valid", errors.Invalid)
	ErrTooLarge          = errors.Key("errors.messages.too_large", "message exceeds the maximum size", errors.Invalid)
	ErrRender            = errors.Key("errors.messages.render_failed", "message could not be rendered", errors.Internal)
	ErrDuplicateKind     = errors.Key("errors.messages.duplicate_kind", "message kind key is already registered", errors.Conflict)
	ErrAlreadyRunning    = errors.Key("errors.messages.already_running", "delivery loop is already running", errors.Conflict)
)
