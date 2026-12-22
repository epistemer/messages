package messages

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epistemer/errors"
	"github.com/epistemer/i18n"
	"github.com/epistemer/i18n/i18ntest"
	"github.com/epistemer/messages/internal/testtext"
	"go.etcd.io/bbolt"
)

var (
	testL10nAppTitle = i18n.Key("messages.test.app_title", "Confab")
	testL10nSubject  = i18n.Key("messages.test.subject", "Hello %s")
	testL10nText     = i18n.Key("messages.test.text", "Welcome %s, your code is %s.")
)

type testConfig struct {
	retryAttempts  int
	retryMaxAge    time.Duration
	attemptTimeout time.Duration
	retention      time.Duration
	maxSize        int
	fromAddress    string
	fromName       string
	domain         string
}

func defaultTestConfig() *testConfig {
	return &testConfig{
		retryAttempts:  3,
		retryMaxAge:    24 * time.Hour,
		attemptTimeout: 10 * time.Second,
		retention:      7 * 24 * time.Hour,
		maxSize:        262144,
		fromAddress:    "noreply@confab.example",
		fromName:       "Confab",
		domain:         "mail.confab.example",
	}
}

func (c *testConfig) MessagesRetryAttempts() int            { return c.retryAttempts }
func (c *testConfig) MessagesRetryMaxAge() time.Duration    { return c.retryMaxAge }
func (c *testConfig) MessagesAttemptTimeout() time.Duration { return c.attemptTimeout }
func (c *testConfig) MessagesRetention() time.Duration      { return c.retention }
func (c *testConfig) MessagesMaxSize() int                  { return c.maxSize }
func (c *testConfig) MessagesEmailFromAddress() string      { return c.fromAddress }
func (c *testConfig) MessagesEmailFromName() string         { return c.fromName }
func (c *testConfig) MessagesEmailDomain() string           { return c.domain }

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(t time.Time) *testClock {
	return &testClock{now: t}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeTransport struct {
	mu        sync.Mutex
	delivered []Envelope
	errFn     func(ctx context.Context, e Envelope) error
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{}
}

func (f *fakeTransport) Deliver(ctx context.Context, e Envelope) error {
	f.mu.Lock()
	fn := f.errFn
	f.mu.Unlock()
	if fn != nil {
		if err := fn(ctx, e); err != nil {
			return err
		}
	}
	f.mu.Lock()
	f.delivered = append(f.delivered, e)
	f.mu.Unlock()
	return nil
}

func (f *fakeTransport) Sent() []Envelope {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Envelope, len(f.delivered))
	copy(out, f.delivered)
	return out
}

func (f *fakeTransport) SetFunc(fn func(ctx context.Context, e Envelope) error) {
	f.mu.Lock()
	f.errFn = fn
	f.mu.Unlock()
}

type fakeRecorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *fakeRecorder) Record(_ context.Context, e Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *fakeRecorder) Events() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, len(r.events))
	copy(out, r.events)
	return out
}

func openTestDB(t *testing.T) (*bbolt.DB, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.db")
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db, path
}

func newTestTranslator(t *testing.T) *i18n.Translator {
	t.Helper()
	tr := i18ntest.New(t, i18n.Locale{Code: "en", NativeName: "English"})
	if err := tr.CreateLocale(i18n.Locale{Code: "ar", RTL: true}); err != nil {
		t.Fatalf("CreateLocale(ar): %v", err)
	}
	return tr
}

func TestNewValidation(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)

	tests := []struct {
		name    string
		db      *bbolt.DB
		cfg     Config
		tr      *i18n.Translator
		opts    []Option
		wantErr bool
	}{
		{
			name:    "valid defaults",
			db:      db,
			cfg:     defaultTestConfig(),
			tr:      tr,
			wantErr: false,
		},
		{
			name:    "nil db",
			db:      nil,
			cfg:     defaultTestConfig(),
			tr:      tr,
			wantErr: true,
		},
		{
			name:    "nil cfg",
			db:      db,
			cfg:     nil,
			tr:      tr,
			wantErr: true,
		},
		{
			name: "zero retry attempts",
			db:   db,
			cfg: func() Config {
				c := defaultTestConfig()
				c.retryAttempts = 0
				return c
			}(),
			tr:      tr,
			wantErr: true,
		},
		{
			name: "zero retry max age",
			db:   db,
			cfg: func() Config {
				c := defaultTestConfig()
				c.retryMaxAge = 0
				return c
			}(),
			tr:      tr,
			wantErr: true,
		},
		{
			name: "zero attempt timeout",
			db:   db,
			cfg: func() Config {
				c := defaultTestConfig()
				c.attemptTimeout = 0
				return c
			}(),
			tr:      tr,
			wantErr: true,
		},
		{
			name: "zero retention",
			db:   db,
			cfg: func() Config {
				c := defaultTestConfig()
				c.retention = 0
				return c
			}(),
			tr:      tr,
			wantErr: true,
		},
		{
			name: "zero max size",
			db:   db,
			cfg: func() Config {
				c := defaultTestConfig()
				c.maxSize = 0
				return c
			}(),
			tr:      tr,
			wantErr: true,
		},
		{
			name:    "empty bucket name",
			db:      db,
			cfg:     defaultTestConfig(),
			tr:      tr,
			opts:    []Option{WithBucket("")},
			wantErr: true,
		},
		{
			name:    "custom bucket name",
			db:      db,
			cfg:     defaultTestConfig(),
			tr:      tr,
			opts:    []Option{WithBucket("custom_outbox")},
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := New(tc.db, tc.cfg, tc.tr, tc.opts...)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("New succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("New failed: %v", err)
			}
			if m == nil {
				t.Fatalf("New returned nil *Messages")
			}
		})
	}
}

func TestEmailLayout(t *testing.T) {
	tr := newTestTranslator(t)
	if err := tr.Set("ar", testL10nAppTitle.K(), testtext.Arabic("confab")); err != nil {
		t.Fatalf("tr.Set: %v", err)
	}

	tests := []struct {
		name         string
		locale       string
		appTitle     i18n.Ter
		heading      string
		body         string
		highlight    string
		wantContains []string
		wantAbsent   []string
	}{
		{
			name:      "english LTR with title and highlight",
			locale:    "en",
			appTitle:  testL10nAppTitle,
			heading:   "Sign in to <Confab>",
			body:      "Use this code & keep it safe:",
			highlight: "849201",
			wantContains: []string{
				`<html lang="en" dir="ltr">`,
				`<body dir="ltr"`,
				`>Confab</div>`,
				`Sign in to &lt;Confab&gt;</h1>`,
				`Use this code &amp; keep it safe:</p>`,
				`<div dir="ltr" style="font-family:monospace;`,
				`>849201</div>`,
			},
		},
		{
			name:      "arabic RTL without title or highlight",
			locale:    "ar",
			appTitle:  nil,
			heading:   testtext.Arabic("password change"),
			body:      testtext.Arabic("your password was changed") + ".",
			highlight: "",
			wantContains: []string{
				`<html lang="ar" dir="rtl">`,
				`<body dir="rtl"`,
				`>` + testtext.Arabic("password change") + `</h1>`,
				`>` + testtext.Arabic("your password was changed") + `.</p>`,
			},
			wantAbsent: []string{
				`color:#6b7280;margin-bottom:12px;`,
				`font-family:monospace`,
			},
		},
		{
			name:      "arabic RTL with translated title and LTR highlight URL",
			locale:    "ar",
			appTitle:  testL10nAppTitle,
			heading:   testtext.Arabic("reset"),
			body:      testtext.Arabic("open the link") + ":",
			highlight: "https://confab.example/recover?token=abc&x=1",
			wantContains: []string{
				`<html lang="ar" dir="rtl">`,
				`>` + testtext.Arabic("confab") + `</div>`,
				`<div dir="ltr" style="font-family:monospace;`,
				`https://confab.example/recover?token=abc&amp;x=1</div>`,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := i18ntest.Context(t, tr, tc.locale)
			r := EmailLayout(tc.appTitle, tc.heading, tc.body, tc.highlight)
			var buf bytes.Buffer
			if err := r.Render(ctx, &buf); err != nil {
				t.Fatalf("EmailLayout.Render: %v", err)
			}
			got := buf.String()
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("rendered HTML missing %q:\n%s", want, got)
				}
			}
			for _, forbid := range tc.wantAbsent {
				if strings.Contains(got, forbid) {
					t.Fatalf("rendered HTML unexpectedly contains %q:\n%s", forbid, got)
				}
			}
		})
	}
}

func TestSendRefusals(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	const secretLeakMarker = "SENSITIVE_BODY_CONTENT_DO_NOT_LEAK_IN_ERROR"

	emailOnlyKind := Declare(Spec[string]{
		Key:      "test.email_only",
		Channels: Email,
		Subject:  func(_ context.Context, s string) string { return s },
		Text:     func(_ context.Context, _ string) string { return secretLeakMarker },
	})
	smsSecretKind := Declare(Spec[string]{
		Key:      "test.sms_secret",
		Channels: SMS,
		Secret:   true,
		Text:     func(_ context.Context, s string) string { return secretLeakMarker + ":" + s },
	})
	pushKind := Declare(Spec[map[string]string]{
		Key:      "test.push_data",
		Channels: Push,
		Subject:  func(_ context.Context, _ map[string]string) string { return "Title" },
		Text:     func(_ context.Context, _ map[string]string) string { return secretLeakMarker },
		Data:     func(_ context.Context, d map[string]string) map[string]string { return d },
	})
	htmlErrCause := errors.New("template disk error")
	htmlFailKind := Declare(Spec[bool]{
		Key:      "test.html_fail",
		Channels: Email,
		Subject:  func(_ context.Context, _ bool) string { return "Subject" },
		Text:     func(_ context.Context, _ bool) string { return secretLeakMarker },
		HTML: func(_ context.Context, returnErr bool) Renderer {
			return RendererFunc(func(_ context.Context, _ io.Writer) error {
				if returnErr {
					return htmlErrCause
				}
				return nil // writes 0 bytes
			})
		},
	})
	duplicateKind1 := Declare(Spec[string]{
		Key:      "test.duplicate_key",
		Channels: SMS,
		Text:     func(_ context.Context, s string) string { return s },
	})
	duplicateKind2 := Declare(Spec[string]{
		Key:      "test.duplicate_key",
		Channels: SMS,
		Text:     func(_ context.Context, s string) string { return s },
	})

	tests := []struct {
		name    string
		setup   func(t *testing.T, cfg *testConfig) ([]Option, func(m *Messages))
		to      Recipient
		msg     Message
		wantErr error
	}{
		{
			name:    "zero channel",
			to:      Recipient{Channel: 0, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrChannelNotAllowed,
		},
		{
			name:    "multi-bit channel in Recipient",
			to:      Recipient{Channel: Email | SMS, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrChannelNotAllowed,
		},
		{
			name:    "unknown channel bit in Recipient",
			to:      Recipient{Channel: Channel(16), Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrChannelNotAllowed,
		},
		{
			name:    "channel outside Spec.Channels",
			to:      Recipient{Channel: SMS, Address: "+201012345678"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrChannelNotAllowed,
		},
		{
			name:    "zero-value Message",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     Message{},
			wantErr: ErrChannelNotAllowed,
		},
		{
			name: "no transport registered for channel",
			setup: func(_ *testing.T, _ *testConfig) ([]Option, func(m *Messages)) {
				return []Option{WithTransport(SMS, newFakeTransport())}, nil
			},
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrNoTransport,
		},
		{
			name: "duplicate kind key from distinct *Kind pointer",
			setup: func(t *testing.T, _ *testConfig) ([]Option, func(m *Messages)) {
				return nil, func(m *Messages) {
					if _, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, duplicateKind1.With("first")); err != nil {
						t.Fatalf("first Send for duplicateKind1 failed: %v", err)
					}
				}
			},
			to:      Recipient{Channel: SMS, Address: "+201012345678"},
			msg:     duplicateKind2.With("second"),
			wantErr: ErrDuplicateKind,
		},
		{
			name:    "invalid Email address: empty",
			to:      Recipient{Channel: Email, Address: ""},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid Email address: not an email",
			to:      Recipient{Channel: Email, Address: "not-an-email"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid Email address: display name form",
			to:      Recipient{Channel: Email, Address: "Alice <alice@confab.example>"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid Email address: angle brackets without name",
			to:      Recipient{Channel: Email, Address: "<alice@confab.example>"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid Email address: surrounding whitespace",
			to:      Recipient{Channel: Email, Address: " alice@confab.example "},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid SMS address: missing plus",
			to:      Recipient{Channel: SMS, Address: "201012345678"},
			msg:     smsSecretKind.With("1234").NotAfter(t0.Add(5 * time.Minute)),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid SMS address: leading zero country code",
			to:      Recipient{Channel: SMS, Address: "+01012345678"},
			msg:     smsSecretKind.With("1234").NotAfter(t0.Add(5 * time.Minute)),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid SMS address: too short (< 7 digits)",
			to:      Recipient{Channel: SMS, Address: "+123456"},
			msg:     smsSecretKind.With("1234").NotAfter(t0.Add(5 * time.Minute)),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid SMS address: too long (> 15 digits)",
			to:      Recipient{Channel: SMS, Address: "+1234567890123456"},
			msg:     smsSecretKind.With("1234").NotAfter(t0.Add(5 * time.Minute)),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "invalid Push address: empty",
			to:      Recipient{Channel: Push, Address: ""},
			msg:     pushKind.With(nil),
			wantErr: ErrInvalidAddress,
		},
		{
			name:    "control char CR/LF in to.Address",
			to:      Recipient{Channel: Email, Address: "user@confab.example\r\nBcc: attacker@evil.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrControlChar,
		},
		{
			name:    "control char NUL in to.Name",
			to:      Recipient{Channel: Email, Address: "user@confab.example", Name: "Alice\x00Bob"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrControlChar,
		},
		{
			name:    "control char DEL (0x7f) in to.Name",
			to:      Recipient{Channel: Email, Address: "user@confab.example", Name: "Alice\x7f"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrControlChar,
		},
		{
			name: "control char in configured From.Address",
			setup: func(_ *testing.T, cfg *testConfig) ([]Option, func(m *Messages)) {
				cfg.fromAddress = "noreply@confab.example\n"
				return nil, nil
			},
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrControlChar,
		},
		{
			name: "control char in configured From.Name",
			setup: func(_ *testing.T, cfg *testConfig) ([]Option, func(m *Messages)) {
				cfg.fromName = "Confab\r\nX-Injected: 1"
				return nil, nil
			},
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello"),
			wantErr: ErrControlChar,
		},
		{
			name:    "control char in rendered Subject",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Welcome\r\nBcc: leak@evil.example"),
			wantErr: ErrControlChar,
		},
		{
			name:    "secret kind without NotAfter deadline",
			to:      Recipient{Channel: SMS, Address: "+201012345678"},
			msg:     smsSecretKind.With("999999"),
			wantErr: ErrMissingDeadline,
		},
		{
			name:    "NotAfter in the past",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello").NotAfter(t0.Add(-time.Second)),
			wantErr: ErrInvalidWindow,
		},
		{
			name:    "NotAfter equal to now",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello").NotAfter(t0),
			wantErr: ErrInvalidWindow,
		},
		{
			name:    "NotAfter before NotBefore",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello").NotBefore(t0.Add(10 * time.Minute)).NotAfter(t0.Add(5 * time.Minute)),
			wantErr: ErrInvalidWindow,
		},
		{
			name:    "NotAfter equal to NotBefore",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     emailOnlyKind.With("Hello").NotBefore(t0.Add(10 * time.Minute)).NotAfter(t0.Add(10 * time.Minute)),
			wantErr: ErrInvalidWindow,
		},
		{
			name:    "HTML renderer returns error",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     htmlFailKind.With(true),
			wantErr: ErrRender,
		},
		{
			name:    "HTML renderer writes zero bytes",
			to:      Recipient{Channel: Email, Address: "user@confab.example"},
			msg:     htmlFailKind.With(false),
			wantErr: ErrRender,
		},
		{
			name: "rendered envelope exceeds MessagesMaxSize (with Data bytes)",
			setup: func(_ *testing.T, cfg *testConfig) ([]Option, func(m *Messages)) {
				cfg.maxSize = 50
				return nil, nil
			},
			to:      Recipient{Channel: Push, Address: "device-token-1"},
			msg:     pushKind.With(map[string]string{"extra": strings.Repeat("x", 30)}),
			wantErr: ErrTooLarge,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, _ := openTestDB(t)
			tr := newTestTranslator(t)
			cfg := defaultTestConfig()
			clk := newTestClock(t0)

			opts := []Option{
				WithClock(clk.Now),
				WithTransport(Email, newFakeTransport()),
				WithTransport(SMS, newFakeTransport()),
				WithTransport(Push, newFakeTransport()),
			}
			var preSend func(m *Messages)
			if tc.setup != nil {
				customOpts, fn := tc.setup(t, cfg)
				if customOpts != nil {
					opts = append([]Option{WithClock(clk.Now)}, customOpts...)
				}
				preSend = fn
			}

			m, err := New(db, cfg, tr, opts...)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if preSend != nil {
				preSend(m)
			}

			id, err := m.Send(context.Background(), tc.to, tc.msg)
			if err == nil {
				t.Fatalf("Send succeeded with id=%q, want error %v", id, tc.wantErr)
			}
			if id != "" {
				t.Fatalf("Send returned non-empty ID %q on error", id)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Send error = %v, want errors.Is(_, %v)", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), secretLeakMarker) {
				t.Fatalf("Send error text leaked message body: %q", err.Error())
			}
		})
	}
}

func TestChannelRenderingRulesAndLocale(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	if err := tr.Set("ar", testL10nSubject.K(), testtext.Arabic("hello")+" %s"); err != nil {
		t.Fatalf("tr.Set: %v", err)
	}
	if err := tr.Set("ar", testL10nText.K(), testtext.Arabic("hello %s, your code is")+" %s."); err != nil {
		t.Fatalf("tr.Set: %v", err)
	}
	if err := tr.Set("ar", testL10nAppTitle.K(), testtext.Arabic("confab")); err != nil {
		t.Fatalf("tr.Set: %v", err)
	}

	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	cfg := defaultTestConfig()
	cfg.domain = "" // Verify fallback to FromAddress domain ("confab.example")

	emailTr := newFakeTransport()
	smsTr := newFakeTransport()
	pushTr := newFakeTransport()

	m, err := New(db, cfg, tr,
		WithClock(clk.Now),
		WithTransport(Email, emailTr),
		WithTransport(SMS, smsTr),
		WithTransport(Push, pushTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	type payload struct {
		Name string
		Code string
	}

	var subjectCalls, textCalls, htmlCalls, dataCalls int
	multiKind := Declare(Spec[payload]{
		Key:      "test.multi_channel",
		Channels: Email | SMS | Push,
		Subject: func(ctx context.Context, p payload) string {
			subjectCalls++
			return testL10nSubject.T(ctx, p.Name)
		},
		Text: func(ctx context.Context, p payload) string {
			textCalls++
			return testL10nText.T(ctx, p.Name, p.Code)
		},
		HTML: func(ctx context.Context, p payload) Renderer {
			htmlCalls++
			return EmailLayout(testL10nAppTitle, testL10nSubject.T(ctx, p.Name), testL10nText.T(ctx, p.Name, p.Code), p.Code)
		},
		Data: func(_ context.Context, p payload) map[string]string {
			dataCalls++
			return map[string]string{"code": p.Code}
		},
	})

	// 1. Email in Arabic ("ar-EG" matched to "ar"): calls Subject, Text, HTML, skips Data.
	subjectCalls, textCalls, htmlCalls, dataCalls = 0, 0, 0, 0
	emailID, err := m.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "sara@confab.example",
		Name:    testtext.Arabic("sara"),
		Locale:  "ar-EG",
	}, multiKind.With(payload{Name: testtext.Arabic("sara"), Code: "112233"}))
	if err != nil {
		t.Fatalf("Send Email: %v", err)
	}
	if subjectCalls != 1 || textCalls != 1 || htmlCalls != 1 || dataCalls != 0 {
		t.Fatalf("Email call counts: subject=%d text=%d html=%d data=%d, want 1,1,1,0", subjectCalls, textCalls, htmlCalls, dataCalls)
	}
	validateIDFormat(t, emailID)

	// 2. SMS in default locale (""): calls Text only; Subject, HTML, Data are not called.
	subjectCalls, textCalls, htmlCalls, dataCalls = 0, 0, 0, 0
	smsID, err := m.Send(context.Background(), Recipient{
		Channel: SMS,
		Address: "+201012345678",
	}, multiKind.With(payload{Name: "Sara", Code: "445566"}))
	if err != nil {
		t.Fatalf("Send SMS: %v", err)
	}
	if subjectCalls != 0 || textCalls != 1 || htmlCalls != 0 || dataCalls != 0 {
		t.Fatalf("SMS call counts: subject=%d text=%d html=%d data=%d, want 0,1,0,0", subjectCalls, textCalls, htmlCalls, dataCalls)
	}
	validateIDFormat(t, smsID)

	// 3. Push: calls Subject, Text, Data; HTML is not called.
	subjectCalls, textCalls, htmlCalls, dataCalls = 0, 0, 0, 0
	deadline := t0.Add(15 * time.Minute)
	pushID, err := m.Send(context.Background(), Recipient{
		Channel: Push,
		Address: `{"endpoint":"https://push.confab.example/sub/1"}`,
		Locale:  "en",
	}, multiKind.With(payload{Name: "Sara", Code: "778899"}).NotAfter(deadline))
	if err != nil {
		t.Fatalf("Send Push: %v", err)
	}
	if subjectCalls != 1 || textCalls != 1 || htmlCalls != 0 || dataCalls != 1 {
		t.Fatalf("Push call counts: subject=%d text=%d html=%d data=%d, want 1,1,0,1", subjectCalls, textCalls, htmlCalls, dataCalls)
	}
	validateIDFormat(t, pushID)

	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Verify delivered Email envelope.
	emailSent := emailTr.Sent()
	if len(emailSent) != 1 {
		t.Fatalf("expected 1 delivered email, got %d", len(emailSent))
	}
	eEnv := emailSent[0]
	wantMsgID := "<" + string(emailID) + "@confab.example>"
	if eEnv.ID != emailID || eEnv.MessageID != wantMsgID {
		t.Fatalf("Email ID/MessageID = (%q, %q), want (%q, %q)", eEnv.ID, eEnv.MessageID, emailID, wantMsgID)
	}
	if eEnv.From.Address != "noreply@confab.example" || eEnv.From.Name != "Confab" {
		t.Fatalf("Email From = %+v", eEnv.From)
	}
	if eEnv.Subject != testtext.Arabic("hello sara") {
		t.Fatalf("Email Subject = %q, want Arabic translation", eEnv.Subject)
	}
	if eEnv.Text != testtext.Arabic("hello sara, your code is")+" 112233." {
		t.Fatalf("Email Text = %q, want Arabic translation", eEnv.Text)
	}
	if !strings.Contains(eEnv.HTML, `<html lang="ar" dir="rtl">`) || !strings.Contains(eEnv.HTML, `>`+testtext.Arabic("confab")+`</div>`) {
		t.Fatalf("Email HTML missing RTL or Arabic app title:\n%s", eEnv.HTML)
	}
	if eEnv.Data != nil || eEnv.Attempt != 1 {
		t.Fatalf("Email Data=%v Attempt=%d, want nil and 1", eEnv.Data, eEnv.Attempt)
	}

	// Verify delivered SMS envelope: no Subject, no HTML, no Data, no MessageID, zero From.
	smsSent := smsTr.Sent()
	if len(smsSent) != 1 {
		t.Fatalf("expected 1 delivered SMS, got %d", len(smsSent))
	}
	sEnv := smsSent[0]
	if sEnv.ID != smsID || sEnv.MessageID != "" || sEnv.From != (Sender{}) {
		t.Fatalf("SMS envelope header fields = %+v", sEnv)
	}
	if sEnv.Subject != "" || sEnv.HTML != "" || sEnv.Data != nil {
		t.Fatalf("SMS envelope Subject=%q HTML=%q Data=%v, want all empty/nil", sEnv.Subject, sEnv.HTML, sEnv.Data)
	}
	if sEnv.Text != "Welcome Sara, your code is 445566." {
		t.Fatalf("SMS Text = %q", sEnv.Text)
	}

	// Verify delivered Push envelope: Subject (title), Text (body), Data, NotAfter, no HTML, no MessageID, zero From.
	pushSent := pushTr.Sent()
	if len(pushSent) != 1 {
		t.Fatalf("expected 1 delivered Push, got %d", len(pushSent))
	}
	pEnv := pushSent[0]
	if pEnv.ID != pushID || pEnv.MessageID != "" || pEnv.From != (Sender{}) {
		t.Fatalf("Push envelope header fields = %+v", pEnv)
	}
	if pEnv.Subject != "Hello Sara" || pEnv.Text != "Welcome Sara, your code is 778899." || pEnv.HTML != "" {
		t.Fatalf("Push Subject=%q Text=%q HTML=%q", pEnv.Subject, pEnv.Text, pEnv.HTML)
	}
	if pEnv.Data["code"] != "778899" || !pEnv.NotAfter.Equal(deadline) {
		t.Fatalf("Push Data=%v NotAfter=%v", pEnv.Data, pEnv.NotAfter)
	}
}

func TestEachPartialFailureAlignment(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)

	pushTr := newFakeTransport()
	m, err := New(db, defaultTestConfig(), tr,
		WithClock(clk.Now),
		WithTransport(Push, pushTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	kind := Declare(Spec[string]{
		Key:      "test.each_push",
		Channels: Push,
		Subject:  func(_ context.Context, _ string) string { return "Alert" },
		Text:     func(_ context.Context, s string) string { return s },
	})

	recipients := []Recipient{
		{Channel: Push, Address: "token-device-1"},
		{Channel: Push, Address: ""},               // fails with ErrInvalidAddress
		{Channel: Push, Address: "token-device-2"}, // succeeds
		{Channel: SMS, Address: "+201012345678"},   // fails with ErrChannelNotAllowed
	}

	ids, err := m.Each(context.Background(), recipients, kind.With("New login"))
	if err == nil {
		t.Fatalf("Each succeeded, expected joined error")
	}
	if !errors.Is(err, ErrInvalidAddress) || !errors.Is(err, ErrChannelNotAllowed) {
		t.Fatalf("Each error = %v, want both ErrInvalidAddress and ErrChannelNotAllowed", err)
	}
	if len(ids) != len(recipients) {
		t.Fatalf("len(ids) = %d, want %d", len(ids), len(recipients))
	}
	if ids[0] == "" || ids[1] != "" || ids[2] == "" || ids[3] != "" {
		t.Fatalf("ids alignment = %v, want [non-empty, empty, non-empty, empty]", ids)
	}

	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := len(pushTr.Sent()); got != 2 {
		t.Fatalf("delivered %d push messages, want 2", got)
	}
}

func validateIDFormat(t *testing.T, id ID) {
	t.Helper()
	if len(id) != 32 {
		t.Fatalf("len(id) = %d (%q), want 32", len(id), id)
	}
	if string(id) != strings.ToLower(string(id)) {
		t.Fatalf("id %q is not lowercase hex", id)
	}
	if _, err := hex.DecodeString(string(id)); err != nil {
		t.Fatalf("id %q is not valid hex: %v", id, err)
	}
}
