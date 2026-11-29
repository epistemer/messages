package messages

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/epistemer/errors"
	"github.com/epistemer/i18n"
	"github.com/epistemer/i18n/i18ntest"
	"go.etcd.io/bbolt"
)

// Ensure go.etcd.io/bbolt stays in go.mod for M2 outbox work.
var _ *bbolt.DB

func TestChannelString(t *testing.T) {
	tests := []struct {
		name string
		ch   Channel
		want string
	}{
		{name: "zero", ch: 0, want: "channel(0)"},
		{name: "negative", ch: -1, want: "channel(-1)"},
		{name: "email", ch: Email, want: "email"},
		{name: "sms", ch: SMS, want: "sms"},
		{name: "push", ch: Push, want: "push"},
		{name: "email|sms", ch: Email | SMS, want: "email|sms"},
		{name: "email|push", ch: Email | Push, want: "email|push"},
		{name: "sms|push", ch: SMS | Push, want: "sms|push"},
		{name: "email|sms|push", ch: Email | SMS | Push, want: "email|sms|push"},
		{name: "unknown bit", ch: Channel(8), want: "channel(8)"},
		{name: "valid and unknown bit", ch: Email | Channel(16), want: "channel(17)"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.ch.String(); got != tc.want {
				t.Fatalf("Channel(%d).String() = %q, want %q", int(tc.ch), got, tc.want)
			}
		})
	}
}

func TestDeclarePanics(t *testing.T) {
	noopSubject := func(context.Context, string) string { return "subject" }
	noopText := func(context.Context, string) string { return "text" }
	noopHTML := func(context.Context, string) Renderer {
		return RendererFunc(func(_ context.Context, w io.Writer) error {
			_, err := io.WriteString(w, "<p>hi</p>")
			return err
		})
	}
	noopData := func(context.Context, string) map[string]string {
		return map[string]string{"k": "v"}
	}

	tests := []struct {
		name      string
		spec      Spec[string]
		wantPanic bool
	}{
		{
			name: "valid SMS only",
			spec: Spec[string]{
				Key:      "test.sms",
				Channels: SMS,
				Text:     noopText,
			},
			wantPanic: false,
		},
		{
			name: "valid Email with HTML",
			spec: Spec[string]{
				Key:      "test.email",
				Channels: Email,
				Subject:  noopSubject,
				Text:     noopText,
				HTML:     noopHTML,
			},
			wantPanic: false,
		},
		{
			name: "valid Push with Data",
			spec: Spec[string]{
				Key:      "test.push",
				Channels: Push,
				Subject:  noopSubject,
				Text:     noopText,
				Data:     noopData,
			},
			wantPanic: false,
		},
		{
			name: "valid all channels with HTML and Data",
			spec: Spec[string]{
				Key:      "test.all",
				Channels: Email | SMS | Push,
				Secret:   true,
				Subject:  noopSubject,
				Text:     noopText,
				HTML:     noopHTML,
				Data:     noopData,
			},
			wantPanic: false,
		},
		{
			name: "empty Key",
			spec: Spec[string]{
				Key:      "",
				Channels: SMS,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "zero Channels",
			spec: Spec[string]{
				Key:      "test.zero_ch",
				Channels: 0,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "negative Channels",
			spec: Spec[string]{
				Key:      "test.neg_ch",
				Channels: -1,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "unknown bit in Channels",
			spec: Spec[string]{
				Key:      "test.bad_ch",
				Channels: Email | Channel(1<<4),
				Subject:  noopSubject,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "nil Text",
			spec: Spec[string]{
				Key:      "test.nil_text",
				Channels: SMS,
				Text:     nil,
			},
			wantPanic: true,
		},
		{
			name: "Email without Subject",
			spec: Spec[string]{
				Key:      "test.email_no_subj",
				Channels: Email,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "Email|SMS without Subject",
			spec: Spec[string]{
				Key:      "test.email_sms_no_subj",
				Channels: Email | SMS,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "Push without Subject",
			spec: Spec[string]{
				Key:      "test.push_no_subj",
				Channels: Push,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "SMS|Push without Subject",
			spec: Spec[string]{
				Key:      "test.sms_push_no_subj",
				Channels: SMS | Push,
				Text:     noopText,
			},
			wantPanic: true,
		},
		{
			name: "HTML without Email (SMS only)",
			spec: Spec[string]{
				Key:      "test.html_on_sms",
				Channels: SMS,
				Text:     noopText,
				HTML:     noopHTML,
			},
			wantPanic: true,
		},
		{
			name: "HTML without Email (Push only)",
			spec: Spec[string]{
				Key:      "test.html_on_push",
				Channels: Push,
				Subject:  noopSubject,
				Text:     noopText,
				HTML:     noopHTML,
			},
			wantPanic: true,
		},
		{
			name: "Data without Push (SMS only)",
			spec: Spec[string]{
				Key:      "test.data_on_sms",
				Channels: SMS,
				Text:     noopText,
				Data:     noopData,
			},
			wantPanic: true,
		},
		{
			name: "Data without Push (Email only)",
			spec: Spec[string]{
				Key:      "test.data_on_email",
				Channels: Email,
				Subject:  noopSubject,
				Text:     noopText,
				Data:     noopData,
			},
			wantPanic: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if tc.wantPanic && r == nil {
					t.Fatalf("Declare did not panic; expected panic")
				}
				if !tc.wantPanic && r != nil {
					t.Fatalf("Declare panicked unexpectedly: %v", r)
				}
			}()
			k := Declare(tc.spec)
			if !tc.wantPanic {
				if k == nil {
					t.Fatalf("Declare returned nil Kind")
				}
				if got := k.Key(); got != tc.spec.Key {
					t.Fatalf("Kind.Key() = %q, want %q", got, tc.spec.Key)
				}
			}
		})
	}
}

func TestKindWithAndMessageWindow(t *testing.T) {
	k := Declare(Spec[int]{
		Key:      "order.shipped",
		Channels: Email | SMS | Push,
		Secret:   true,
		Subject:  func(_ context.Context, id int) string { return fmt.Sprintf("Order #%d", id) },
		Text:     func(_ context.Context, id int) string { return fmt.Sprintf("Shipped #%d", id) },
		HTML: func(_ context.Context, id int) Renderer {
			return RendererFunc(func(_ context.Context, w io.Writer) error {
				_, err := fmt.Fprintf(w, "<b>#%d</b>", id)
				return err
			})
		},
		Data: func(_ context.Context, id int) map[string]string {
			return map[string]string{"order_id": fmt.Sprintf("%d", id)}
		},
	})

	t1 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(15 * time.Minute)

	base := k.With(42)
	msg := base.NotBefore(t1).NotAfter(t2)

	// Ensure NotBefore/NotAfter return copies without mutating original Message.
	if !base.scheduledNotBefore().IsZero() || !base.scheduledNotAfter().IsZero() {
		t.Fatalf("original Message schedule mutated: notBefore=%v notAfter=%v", base.scheduledNotBefore(), base.scheduledNotAfter())
	}
	if !msg.scheduledNotBefore().Equal(t1) {
		t.Fatalf("NotBefore = %v, want %v", msg.scheduledNotBefore(), t1)
	}
	if !msg.scheduledNotAfter().Equal(t2) {
		t.Fatalf("NotAfter = %v, want %v", msg.scheduledNotAfter(), t2)
	}
	if msg.kindKey() != "order.shipped" {
		t.Fatalf("kindKey = %q, want %q", msg.kindKey(), "order.shipped")
	}
	if !msg.isSecret() {
		t.Fatalf("isSecret = false, want true")
	}
	if msg.allowedChannels() != Email|SMS|Push {
		t.Fatalf("allowedChannels = %v, want %v", msg.allowedChannels(), Email|SMS|Push)
	}
	if msg.kindIdentity() == nil {
		t.Fatalf("kindIdentity is nil")
	}

	ctx := context.Background()

	// Email renders Subject, Text, HTML, and skips Data.
	subj, txt, html, data, err := msg.renderParts(ctx, Email)
	if err != nil {
		t.Fatalf("renderParts(Email) error = %v", err)
	}
	if subj != "Order #42" || txt != "Shipped #42" || html != "<b>#42</b>" || data != nil {
		t.Fatalf("renderParts(Email) = (%q, %q, %q, %v)", subj, txt, html, data)
	}

	// SMS renders only Text.
	subj, txt, html, data, err = msg.renderParts(ctx, SMS)
	if err != nil {
		t.Fatalf("renderParts(SMS) error = %v", err)
	}
	if subj != "" || txt != "Shipped #42" || html != "" || data != nil {
		t.Fatalf("renderParts(SMS) = (%q, %q, %q, %v)", subj, txt, html, data)
	}

	// Push renders Subject, Text, Data, and skips HTML.
	subj, txt, html, data, err = msg.renderParts(ctx, Push)
	if err != nil {
		t.Fatalf("renderParts(Push) error = %v", err)
	}
	if subj != "Order #42" || txt != "Shipped #42" || html != "" || data["order_id"] != "42" {
		t.Fatalf("renderParts(Push) = (%q, %q, %q, %v)", subj, txt, html, data)
	}
}

func TestRendererAndTransportFunc(t *testing.T) {
	rf := RendererFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, "rendered")
		return err
	})
	var buf bytes.Buffer
	if err := rf.Render(context.Background(), &buf); err != nil {
		t.Fatalf("RendererFunc.Render: %v", err)
	}
	if buf.String() != "rendered" {
		t.Fatalf("got %q, want %q", buf.String(), "rendered")
	}

	var delivered Envelope
	tf := TransportFunc(func(_ context.Context, e Envelope) error {
		delivered = e
		return nil
	})
	env := Envelope{ID: "abc", Kind: "test.kind"}
	if err := tf.Deliver(context.Background(), env); err != nil {
		t.Fatalf("TransportFunc.Deliver: %v", err)
	}
	if delivered.ID != "abc" || delivered.Kind != "test.kind" {
		t.Fatalf("delivered = %+v", delivered)
	}
}

type customSentinelError struct {
	code int
}

func (e *customSentinelError) Error() string {
	return fmt.Sprintf("custom error %d", e.code)
}

func TestErrorMarkers(t *testing.T) {
	sentinel := errors.New("root cause")
	other := errors.New("other error")
	custom := &customSentinelError{code: 550}

	tests := []struct {
		name           string
		err            error
		wantNil        bool
		wantPermanent  bool
		wantUndeliver  bool
		wantRetryDelay time.Duration
		wantHasRetry   bool
		wantIsSentinel bool
		wantAsCustom   bool
		wantCustomCode int
	}{
		{
			name:    "nil direct",
			err:     nil,
			wantNil: true,
		},
		{
			name:    "Permanent(nil)",
			err:     Permanent(nil),
			wantNil: true,
		},
		{
			name:    "Undeliverable(nil)",
			err:     Undeliverable(nil),
			wantNil: true,
		},
		{
			name:    "RetryAfter(nil)",
			err:     RetryAfter(5*time.Second, nil),
			wantNil: true,
		},
		{
			name:           "plain error",
			err:            sentinel,
			wantIsSentinel: true,
		},
		{
			name:           "Permanent direct",
			err:            Permanent(sentinel),
			wantPermanent:  true,
			wantUndeliver:  false,
			wantIsSentinel: true,
		},
		{
			name:           "Undeliverable direct (also Permanent)",
			err:            Undeliverable(sentinel),
			wantPermanent:  true,
			wantUndeliver:  true,
			wantIsSentinel: true,
		},
		{
			name:           "RetryAfter direct",
			err:            RetryAfter(30*time.Second, sentinel),
			wantPermanent:  false,
			wantUndeliver:  false,
			wantRetryDelay: 30 * time.Second,
			wantHasRetry:   true,
			wantIsSentinel: true,
		},
		{
			name:           "Permanent wrapped with fmt.Errorf %w",
			err:            fmt.Errorf("smtp 535: %w", Permanent(fmt.Errorf("auth: %w", sentinel))),
			wantPermanent:  true,
			wantUndeliver:  false,
			wantIsSentinel: true,
		},
		{
			name:           "Undeliverable wrapped with fmt.Errorf %w and custom error type",
			err:            fmt.Errorf("deliver failed: %w", Undeliverable(fmt.Errorf("rcpt: %w", errors.Join(sentinel, custom)))),
			wantPermanent:  true,
			wantUndeliver:  true,
			wantIsSentinel: true,
			wantAsCustom:   true,
			wantCustomCode: 550,
		},
		{
			name:           "RetryAfter wrapped with fmt.Errorf %w",
			err:            fmt.Errorf("webpush 429: %w", RetryAfter(2*time.Minute, fmt.Errorf("throttle: %w", sentinel))),
			wantRetryDelay: 2 * time.Minute,
			wantHasRetry:   true,
			wantIsSentinel: true,
		},
		{
			name:           "errors.Join with Permanent and RetryAfter",
			err:            errors.Join(other, fmt.Errorf("branch1: %w", Permanent(custom)), fmt.Errorf("branch2: %w", RetryAfter(15*time.Second, sentinel))),
			wantPermanent:  true,
			wantUndeliver:  false,
			wantRetryDelay: 15 * time.Second,
			wantHasRetry:   true,
			wantIsSentinel: true,
			wantAsCustom:   true,
			wantCustomCode: 550,
		},
		{
			name:           "errors.Join with Undeliverable",
			err:            errors.Join(other, Undeliverable(sentinel)),
			wantPermanent:  true,
			wantUndeliver:  true,
			wantIsSentinel: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantNil {
				if tc.err != nil {
					t.Fatalf("got non-nil error %v, want nil", tc.err)
				}
				if IsPermanent(tc.err) {
					t.Fatalf("IsPermanent(nil) = true, want false")
				}
				if IsUndeliverable(tc.err) {
					t.Fatalf("IsUndeliverable(nil) = true, want false")
				}
				if d, ok := RetryDelay(tc.err); ok || d != 0 {
					t.Fatalf("RetryDelay(nil) = (%v, %v), want (0, false)", d, ok)
				}
				return
			}

			if tc.err == nil {
				t.Fatalf("got nil error, want non-nil")
			}
			if got := IsPermanent(tc.err); got != tc.wantPermanent {
				t.Fatalf("IsPermanent = %v, want %v", got, tc.wantPermanent)
			}
			if got := IsUndeliverable(tc.err); got != tc.wantUndeliver {
				t.Fatalf("IsUndeliverable = %v, want %v", got, tc.wantUndeliver)
			}
			d, ok := RetryDelay(tc.err)
			if ok != tc.wantHasRetry || d != tc.wantRetryDelay {
				t.Fatalf("RetryDelay = (%v, %v), want (%v, %v)", d, ok, tc.wantRetryDelay, tc.wantHasRetry)
			}
			if got := errors.Is(tc.err, sentinel); got != tc.wantIsSentinel {
				t.Fatalf("errors.Is(err, sentinel) = %v, want %v", got, tc.wantIsSentinel)
			}
			var target *customSentinelError
			if got := errors.As(tc.err, &target); got != tc.wantAsCustom {
				t.Fatalf("errors.As(err, *customSentinelError) = %v, want %v", got, tc.wantAsCustom)
			} else if tc.wantAsCustom && target.code != tc.wantCustomCode {
				t.Fatalf("customSentinelError.code = %d, want %d", target.code, tc.wantCustomCode)
			}
		})
	}
}

func TestPublicErrors(t *testing.T) {
	tr := i18ntest.New(t, i18n.Locale{Code: "en", NativeName: "English"})
	ctx := i18ntest.Context(t, tr, "en")

	tests := []struct {
		name string
		err  *errors.Def
		key  string
		text string
		kind errors.Kind
	}{
		{
			name: "ErrNotFound",
			err:  ErrNotFound,
			key:  "errors.messages.not_found",
			text: "message not found",
			kind: errors.NotFound,
		},
		{
			name: "ErrNotQueued",
			err:  ErrNotQueued,
			key:  "errors.messages.not_queued",
			text: "message is no longer queued",
			kind: errors.Conflict,
		},
		{
			name: "ErrChannelNotAllowed",
			err:  ErrChannelNotAllowed,
			key:  "errors.messages.channel_not_allowed",
			text: "channel is not allowed for this message kind",
			kind: errors.Invalid,
		},
		{
			name: "ErrNoTransport",
			err:  ErrNoTransport,
			key:  "errors.messages.no_transport",
			text: "no transport is configured for this channel",
			kind: errors.Unavailable,
		},
		{
			name: "ErrInvalidAddress",
			err:  ErrInvalidAddress,
			key:  "errors.messages.invalid_address",
			text: "recipient address is not valid",
			kind: errors.Invalid,
		},
		{
			name: "ErrControlChar",
			err:  ErrControlChar,
			key:  "errors.messages.control_char",
			text: "message header contains a control character",
			kind: errors.Invalid,
		},
		{
			name: "ErrMissingDeadline",
			err:  ErrMissingDeadline,
			key:  "errors.messages.missing_deadline",
			text: "secret message requires an expiry time",
			kind: errors.Invalid,
		},
		{
			name: "ErrInvalidWindow",
			err:  ErrInvalidWindow,
			key:  "errors.messages.invalid_window",
			text: "message delivery window is not valid",
			kind: errors.Invalid,
		},
		{
			name: "ErrTooLarge",
			err:  ErrTooLarge,
			key:  "errors.messages.too_large",
			text: "message exceeds the maximum size",
			kind: errors.Invalid,
		},
		{
			name: "ErrRender",
			err:  ErrRender,
			key:  "errors.messages.render_failed",
			text: "message could not be rendered",
			kind: errors.Internal,
		},
		{
			name: "ErrDuplicateKind",
			err:  ErrDuplicateKind,
			key:  "errors.messages.duplicate_kind",
			text: "message kind key is already registered",
			kind: errors.Conflict,
		},
		{
			name: "ErrAlreadyRunning",
			err:  ErrAlreadyRunning,
			key:  "errors.messages.already_running",
			text: "delivery loop is already running",
			kind: errors.Conflict,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err == nil {
				t.Fatalf("%s is nil", tc.name)
			}
			if got := tc.err.K(); got != tc.key {
				t.Fatalf("%s.K() = %q, want %q", tc.name, got, tc.key)
			}
			if got := tc.err.Error(); got != tc.text {
				t.Fatalf("%s.Error() = %q, want %q", tc.name, got, tc.text)
			}
			if got := errors.T(ctx, tc.err); got != tc.text {
				t.Fatalf("errors.T(%s) = %q, want %q", tc.name, got, tc.text)
			}
			if got := errors.KindOf(tc.err); got != tc.kind {
				t.Fatalf("errors.KindOf(%s) = %v, want %v", tc.name, got, tc.kind)
			}

			// Verify wrapping preserves errors.Is and public message.
			cause := errors.New("underlying cause")
			wrapped := tc.err.Wrap(cause)
			if !errors.Is(wrapped, tc.err) {
				t.Fatalf("errors.Is(wrapped, %s) = false", tc.name)
			}
			if !errors.Is(wrapped, cause) {
				t.Fatalf("errors.Is(wrapped, cause) = false")
			}
			if got := errors.T(ctx, wrapped); got != tc.text {
				t.Fatalf("errors.T(wrapped) = %q, want %q", got, tc.text)
			}
			if got := errors.KindOf(wrapped); got != tc.kind {
				t.Fatalf("errors.KindOf(wrapped) = %v, want %v", got, tc.kind)
			}
		})
	}
}
