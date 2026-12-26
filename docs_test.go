package messages_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/i18n"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/internal/testtext"
	"github.com/epistemer/messages/messagestest"
	"github.com/epistemer/messages/smtp"
	"github.com/epistemer/messages/wire"
	"go.etcd.io/bbolt"
)

// Package-level i18n keys and message kind declarations used by the guide examples.
var (
	L10nAppTitle = i18n.Key("guide.branding.title", "Confab")

	L10nOrderShippedSubject = i18n.Key("guide.order_shipped.subject", "Order %s has shipped")
	L10nOrderShippedText    = i18n.Key("guide.order_shipped.text", "Order %s is on its way. Track it at %s")

	L10nSignInCodeSubject = i18n.Key("guide.sign_in_code.subject", "Your sign-in code")
	L10nSignInCodeText    = i18n.Key("guide.sign_in_code.text", "Your sign-in code is %s.")

	L10nChatAlertSubject = i18n.Key("guide.chat_alert.subject", "New message from %s")
	L10nChatAlertText    = i18n.Key("guide.chat_alert.text", "%s sent you a message.")
)

type OrderShippedData struct {
	OrderID     string
	TrackingURL string
}

var OrderShipped = messages.Declare(messages.Spec[OrderShippedData]{
	Key:      "shop.order_shipped",
	Channels: messages.Email | messages.SMS,
	Subject: func(ctx context.Context, d OrderShippedData) string {
		return L10nOrderShippedSubject.T(ctx, d.OrderID)
	},
	Text: func(ctx context.Context, d OrderShippedData) string {
		return L10nOrderShippedText.T(ctx, d.OrderID, d.TrackingURL)
	},
	HTML: func(ctx context.Context, d OrderShippedData) messages.Renderer {
		return messages.EmailLayout(
			L10nAppTitle,
			L10nOrderShippedSubject.T(ctx, d.OrderID),
			L10nOrderShippedText.T(ctx, d.OrderID, d.TrackingURL),
			d.TrackingURL,
		)
	},
})

type SignInCodeData struct {
	Code string
}

var SignInCode = messages.Declare(messages.Spec[SignInCodeData]{
	Key:      "auth.sign_in_code",
	Channels: messages.Email | messages.SMS,
	Secret:   true,
	Subject: func(ctx context.Context, _ SignInCodeData) string {
		return L10nSignInCodeSubject.T(ctx)
	},
	Text: func(ctx context.Context, d SignInCodeData) string {
		return L10nSignInCodeText.T(ctx, d.Code)
	},
})

type ChatAlertData struct {
	Sender string
	RoomID string
}

var ChatAlert = messages.Declare(messages.Spec[ChatAlertData]{
	Key:      "chat.alert",
	Channels: messages.Push,
	Subject: func(ctx context.Context, d ChatAlertData) string {
		return L10nChatAlertSubject.T(ctx, d.Sender)
	},
	Text: func(ctx context.Context, d ChatAlertData) string {
		return L10nChatAlertText.T(ctx, d.Sender)
	},
	Data: func(_ context.Context, d ChatAlertData) map[string]string {
		return map[string]string{"room_id": d.RoomID}
	},
})

type exampleConfig struct {
	dirPath string
}

func (c exampleConfig) MessagesRetryAttempts() int            { return 3 }
func (c exampleConfig) MessagesRetryMaxAge() time.Duration    { return 24 * time.Hour }
func (c exampleConfig) MessagesAttemptTimeout() time.Duration { return 5 * time.Second }
func (c exampleConfig) MessagesRetention() time.Duration      { return 7 * 24 * time.Hour }
func (c exampleConfig) MessagesMaxSize() int                  { return 262144 }
func (c exampleConfig) MessagesEmailFromAddress() string      { return "noreply@confab.example" }
func (c exampleConfig) MessagesEmailFromName() string         { return "Confab" }
func (c exampleConfig) MessagesEmailDomain() string           { return "confab.example" }
func (c exampleConfig) MessagesEmailTransport() messages.EmailTransport {
	return messages.EmailTransportDir
}
func (c exampleConfig) MessagesSMTPHost() string           { return "localhost" }
func (c exampleConfig) MessagesSMTPPort() int              { return 587 }
func (c exampleConfig) MessagesSMTPUsername() string       { return "" }
func (c exampleConfig) MessagesSMTPPassword() cfgx.Secret  { return cfgx.Secret{} }
func (c exampleConfig) MessagesSMTPTLS() smtp.TLSMode      { return smtp.TLSStartTLS }
func (c exampleConfig) MessagesSMTPTimeout() time.Duration { return 10 * time.Second }
func (c exampleConfig) MessagesDirPath() string            { return c.dirPath }

func openExampleEnv() (*bbolt.DB, *i18n.Translator, exampleConfig, func()) {
	tmp, err := os.MkdirTemp("", "messages-docs-*")
	if err != nil {
		panic(err)
	}
	i18nDB, err := bbolt.Open(filepath.Join(tmp, "i18n.db"), 0o600, nil)
	if err != nil {
		panic(err)
	}
	tr := i18n.New(i18nDB, i18n.Locale{Code: "en", NativeName: "English"}, nil)
	if err := tr.Load(); err != nil {
		panic(err)
	}
	_ = tr.CreateLocale(i18n.Locale{Code: "ar", RTL: true})
	_ = tr.Set("ar", "guide.order_shipped.subject", testtext.Arabic("Order %s has shipped"))
	_ = tr.Set("ar", "guide.order_shipped.text", testtext.Arabic("Order %s is on its way. Track it at %s"))

	db, err := bbolt.Open(filepath.Join(tmp, "messages.db"), 0o600, nil)
	if err != nil {
		panic(err)
	}
	cfg := exampleConfig{dirPath: filepath.Join(tmp, "spool")}
	cleanup := func() {
		_ = db.Close()
		_ = i18nDB.Close()
		_ = os.RemoveAll(tmp)
	}
	return db, tr, cfg, cleanup
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func Example_declare() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	smsOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithTransport(messages.SMS, smsOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	msg := OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-42",
		TrackingURL: "https://confab.example/track/ORD-42",
	})

	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
		Name:    "Sara",
		Locale:  "ar",
	}, msg)
	if err != nil {
		panic(err)
	}
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.SMS,
		Address: "+201001234567",
		Locale:  "en",
	}, msg)
	if err != nil {
		panic(err)
	}
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	emailEnv := emailOut.Sent()[0]
	smsEnv := smsOut.Sent()[0]
	fmt.Println("email subject names the order:", strings.Contains(emailEnv.Subject, "ORD-42"))
	fmt.Println("email subject is translated:", emailEnv.Subject != L10nOrderShippedSubject.T(ctx, "ORD-42"))
	fmt.Println("email has RTL HTML:", strings.Contains(emailEnv.HTML, `dir="rtl"`))
	fmt.Println("sms text:", smsEnv.Text)
	// Output:
	// email subject names the order: true
	// email subject is translated: true
	// email has RTL HTML: true
	// sms text: Order ORD-42 is on its way. Track it at https://confab.example/track/ORD-42
}

func Example_secrets() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	emailOut := messagestest.New()
	var events []messages.Event

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithClock(clock.Now),
		messages.WithLogger(quietLogger()),
		messages.WithRecorder(messages.RecorderFunc(func(_ context.Context, e messages.Event) {
			events = append(events, e)
		})),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	to := messages.Recipient{Channel: messages.Email, Address: "sara@confab.example"}

	// A Secret kind without NotAfter is rejected synchronously at Send.
	_, err = m.Send(ctx, to, SignInCode.With(SignInCodeData{Code: "123456"}))
	fmt.Println("missing deadline:", errors.Is(err, messages.ErrMissingDeadline))

	// Schedule a secret message in the future, then stop Run before it is due.
	id, err := m.Send(ctx, to, SignInCode.With(SignInCodeData{Code: "123456"}).
		NotBefore(clock.Now().Add(time.Minute)).
		NotAfter(clock.Now().Add(5*time.Minute)))
	if err != nil {
		panic(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	cancel()
	_ = m.Run(runCtx)

	rec, err := m.Record(ctx, id)
	if err != nil {
		panic(err)
	}
	fmt.Println("state after Run stops:", rec.State)
	fmt.Println("recorder event:", events[0].State)
	// Output:
	// missing deadline: true
	// state after Run stops: lost
	// recorder event: lost
}

func Example_each() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	pushOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Push, pushOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	devices := []messages.Recipient{
		{Channel: messages.Push, Address: `{"endpoint":"https://push.example/d1"}`},
		{Channel: messages.Push, Address: ""}, // invalid empty token
		{Channel: messages.Push, Address: `{"endpoint":"https://push.example/d2"}`},
	}

	ids, err := m.Each(ctx, devices, ChatAlert.With(ChatAlertData{
		Sender: "Omar",
		RoomID: "room-7",
	}))
	fmt.Println("partial error:", errors.Is(err, messages.ErrInvalidAddress))
	fmt.Println("assigned slots:", ids[0] != "", ids[1] != "", ids[2] != "")

	_ = m.Flush(ctx)
	fmt.Println("delivered count:", len(pushOut.Sent()))
	// Output:
	// partial error: true
	// assigned slots: true false true
	// delivered count: 2
}

func Example_pushRecorder() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	deadSub := `{"endpoint":"https://push.example/gone","keys":{"p256dh":"...","auth":"..."}}`
	var removed []string

	// Transport simulates a push service returning HTTP 410 Gone (messages.Undeliverable).
	pushTr := messages.TransportFunc(func(_ context.Context, _ messages.Envelope) error {
		return messages.Undeliverable(errors.New("webpush: subscription gone (HTTP 410)"))
	})

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Push, pushTr),
		messages.WithLogger(quietLogger()),
		messages.WithRecorder(messages.RecorderFunc(func(_ context.Context, e messages.Event) {
			if e.Channel == messages.Push && e.Reason == messages.ReasonUndeliverable {
				removed = append(removed, e.Address)
			}
		})),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Push,
		Address: deadSub,
	}, ChatAlert.With(ChatAlertData{Sender: "Omar", RoomID: "room-7"}))
	if err != nil {
		panic(err)
	}
	_ = m.Flush(ctx)

	fmt.Println("removed dead subscription:", len(removed) == 1 && removed[0] == deadSub)
	// Output:
	// removed dead subscription: true
}

func Example_deliveryGuarantees() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	emailOut := messagestest.New()
	emailOut.Fail(errors.New("temporary network timeout"))

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithClock(clock.Now),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-99",
		TrackingURL: "https://confab.example/track/ORD-99",
	}))
	if err != nil {
		panic(err)
	}

	// Attempt 1 fails with a temporary error and schedules a retry backoff.
	_ = m.Flush(ctx)

	// Advance past the 1s first-retry backoff and flush again.
	clock.Advance(2 * time.Second)
	_ = m.Flush(ctx)

	env := emailOut.Sent()[0]
	fmt.Println("attempt:", env.Attempt)
	fmt.Println("stable ID:", env.ID == id)
	fmt.Println("stable Message-ID:", env.MessageID == "<"+string(id)+"@confab.example>")
	// Output:
	// attempt: 2
	// stable ID: true
	// stable Message-ID: true
}

func Example_deliver() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	mail := func() string {
		err := m.Deliver(context.Background(), messages.Recipient{
			Channel: messages.Email,
			Address: "sara@confab.example",
		}, OrderShipped.With(OrderShippedData{
			OrderID:     "ORD-99",
			TrackingURL: "https://confab.example/track/ORD-99",
		}))
		switch wait, _ := messages.RetryDelay(err); {
		case err == nil:
			return "sent"
		case messages.IsPermanent(err):
			return "not sent, and never will be" // in a job: jobs.Permanent(err)
		case wait > 0:
			return "again in " + wait.String() // in a job: jobs.RetryAfter(wait, err)
		default:
			return "try again" // in a job: return err
		}
	}

	emailOut.Fail(messages.RetryAfter(time.Minute, errors.New("too many messages")))
	fmt.Println(mail())
	fmt.Println(mail())
	emailOut.Fail(messages.Undeliverable(errors.New("no such user")))
	fmt.Println(mail())
	// Output:
	// again in 1m0s
	// sent
	// not sent, and never will be
}

func Example_wire() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailTr, err := wire.NewEmailTransport(cfg, quietLogger())
	if err != nil {
		panic(err)
	}
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailTr),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-10",
		TrackingURL: "https://confab.example/track/ORD-10",
	}))
	if err != nil {
		panic(err)
	}
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	_, statErr := os.Stat(filepath.Join(cfg.MessagesDirPath(), string(id)+".eml"))
	fmt.Println("wrote .eml file:", statErr == nil)
	// Output:
	// wrote .eml file: true
}

type smsHTTPTransport struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func (t *smsHTTPTransport) Deliver(ctx context.Context, e messages.Envelope) error {
	payload, err := json.Marshal(map[string]string{
		"to":   e.To.Address,
		"body": e.Text,
	})
	if err != nil {
		return messages.Permanent(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return messages.Permanent(err)
	}
	req.Header.Set("Authorization", "Bearer "+t.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", string(e.ID))

	resp, err := t.client.Do(req)
	if err != nil {
		return err // temporary network failure: retry with backoff
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return messages.Undeliverable(fmt.Errorf("sms: unallocated number (HTTP %d)", resp.StatusCode))
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		var wait time.Duration
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			wait = time.Duration(secs) * time.Second
		}
		return messages.RetryAfter(wait, fmt.Errorf("sms: rate limited (HTTP %d)", resp.StatusCode))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return messages.Permanent(fmt.Errorf("sms: request rejected (HTTP %d)", resp.StatusCode))
	default:
		return fmt.Errorf("sms: upstream failure (HTTP %d)", resp.StatusCode)
	}
}

func Example_customSMSTransport() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			To string `json:"to"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.To {
		case "+201000000000":
			w.WriteHeader(http.StatusNotFound)
		case "+201000000001":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		case "+201000000002":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	tr := &smsHTTPTransport{
		endpoint: srv.URL,
		apiKey:   "test-key",
		client:   srv.Client(),
	}
	ctx := context.Background()

	errGone := tr.Deliver(ctx, messages.Envelope{
		ID:   "0123456789abcdef0123456789abcdef",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201000000000"},
		Text: "Hello",
	})
	errRate := tr.Deliver(ctx, messages.Envelope{
		ID:   "0123456789abcdef0123456789abcdef",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201000000001"},
		Text: "Hello",
	})
	errAuth := tr.Deliver(ctx, messages.Envelope{
		ID:   "0123456789abcdef0123456789abcdef",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201000000002"},
		Text: "Hello",
	})

	delay, hasDelay := messages.RetryDelay(errRate)
	fmt.Println("404 undeliverable:", messages.IsUndeliverable(errGone), "permanent:", messages.IsPermanent(errGone))
	fmt.Println("429 retry delay:", hasDelay, delay)
	fmt.Println("401 permanent:", messages.IsPermanent(errAuth), "undeliverable:", messages.IsUndeliverable(errAuth))
	// Output:
	// 404 undeliverable: true permanent: true
	// 429 retry delay: true 30s
	// 401 permanent: true undeliverable: false
}

func Example_cliFlush() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-77",
		TrackingURL: "https://confab.example/track/ORD-77",
	}))
	if err != nil {
		panic(err)
	}

	// A one-shot CLI command does not start m.Run; it calls m.Flush before exiting.
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	rec, err := m.Record(ctx, id)
	if err != nil {
		panic(err)
	}
	fmt.Println("state after Flush:", rec.State, "attempts:", rec.Attempts)
	// Output:
	// state after Flush: sent attempts: 1
}

func Example_compact() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-88",
		TrackingURL: "https://confab.example/track/ORD-88",
	}))
	if err != nil {
		panic(err)
	}
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	compactPath := filepath.Join(filepath.Dir(db.Path()), "messages.compact.db")
	dst, err := bbolt.Open(compactPath, 0o600, nil)
	if err != nil {
		panic(err)
	}
	if err := m.Compact(dst); err != nil {
		panic(err)
	}
	if err := dst.Close(); err != nil {
		panic(err)
	}

	info, err := os.Stat(compactPath)
	fmt.Println("compacted file created:", err == nil && info.Size() > 0)
	// Output:
	// compacted file created: true
}

type exampleTB struct{ testing.TB }

func (exampleTB) Helper()                  {}
func (exampleTB) Context() context.Context { return context.Background() }

func Example_messagestest() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	var t testing.TB = exampleTB{}
	clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	emailOut := messagestest.New()

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithClock(clock.Now),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-55",
		TrackingURL: "https://confab.example/track/ORD-55",
	}).NotBefore(clock.Now().Add(10*time.Minute)))
	if err != nil {
		panic(err)
	}

	clock.Advance(10 * time.Minute)
	messagestest.Flush(t, m)

	env := messagestest.AssertSent(t, emailOut, OrderShipped.Key(), "sara@confab.example")
	fmt.Println("asserted kind:", env.Kind, "subject:", env.Subject)
	// Output:
	// asserted kind: shop.order_shipped subject: Order ORD-55 has shipped
}
