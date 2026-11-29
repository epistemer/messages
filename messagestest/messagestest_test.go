package messagestest_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epistemer/errors"
	"github.com/epistemer/i18n"
	"github.com/epistemer/i18n/i18ntest"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/messagestest"
	"go.etcd.io/bbolt"
)

type fakeTB struct {
	testing.TB
	helperCalled bool
	fatalfCalled bool
	fatalCalled  bool
	fatalMsg     string
}

func (f *fakeTB) Helper() {
	f.helperCalled = true
}

func (f *fakeTB) Fatalf(format string, args ...any) {
	f.fatalfCalled = true
	f.fatalMsg = fmt.Sprintf(format, args...)
}

func (f *fakeTB) Fatal(args ...any) {
	f.fatalCalled = true
	f.fatalMsg = fmt.Sprint(args...)
}

type fakeContextTB struct {
	fakeTB
	ctx context.Context
}

func (f *fakeContextTB) Context() context.Context {
	if f.ctx != nil {
		return f.ctx
	}
	return f.fakeTB.Context()
}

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

func (c *testConfig) MessagesRetryAttempts() int            { return c.retryAttempts }
func (c *testConfig) MessagesRetryMaxAge() time.Duration    { return c.retryMaxAge }
func (c *testConfig) MessagesAttemptTimeout() time.Duration { return c.attemptTimeout }
func (c *testConfig) MessagesRetention() time.Duration      { return c.retention }
func (c *testConfig) MessagesMaxSize() int                  { return c.maxSize }
func (c *testConfig) MessagesEmailFromAddress() string      { return c.fromAddress }
func (c *testConfig) MessagesEmailFromName() string         { return c.fromName }
func (c *testConfig) MessagesEmailDomain() string           { return c.domain }

func defaultTestConfig() *testConfig {
	return &testConfig{
		retryAttempts:  3,
		retryMaxAge:    24 * time.Hour,
		attemptTimeout: 10 * time.Second,
		retention:      7 * 24 * time.Hour,
		maxSize:        262144,
		fromAddress:    "noreply@example.com",
		fromName:       "Test Sender",
		domain:         "example.com",
	}
}

func openTestDB(t *testing.T) *bbolt.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "outbox.db")
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func TestAssertSent(t *testing.T) {
	t.Run("success returns most recent match", func(t *testing.T) {
		outbox := messagestest.New()
		ctx := context.Background()

		env1 := messages.Envelope{
			ID:      "id-1",
			Kind:    "welcome",
			To:      messages.Recipient{Channel: messages.Email, Address: "alice@example.com"},
			Subject: "Welcome 1",
			Text:    "Hello 1",
		}
		env2 := messages.Envelope{
			ID:      "id-2",
			Kind:    "welcome",
			To:      messages.Recipient{Channel: messages.Email, Address: "alice@example.com"},
			Subject: "Welcome 2",
			Text:    "Hello 2",
		}
		if err := outbox.Deliver(ctx, env1); err != nil {
			t.Fatalf("Deliver env1: %v", err)
		}
		if err := outbox.Deliver(ctx, env2); err != nil {
			t.Fatalf("Deliver env2: %v", err)
		}

		fake := &fakeTB{TB: t}
		matched := messagestest.AssertSent(fake, outbox, "welcome", "alice@example.com")
		if fake.fatalfCalled {
			t.Fatalf("unexpected Fatalf: %s", fake.fatalMsg)
		}
		if !fake.helperCalled {
			t.Errorf("expected Helper() to be called")
		}
		if matched.ID != "id-2" {
			t.Errorf("expected most recent envelope id-2, got %s", matched.ID)
		}
		if matched.Subject != "Welcome 2" {
			t.Errorf("expected Subject 'Welcome 2', got %s", matched.Subject)
		}
	})

	t.Run("failure on empty outbox", func(t *testing.T) {
		outbox := messagestest.New()
		fake := &fakeTB{TB: t}

		messagestest.AssertSent(fake, outbox, "alert", "bob@example.com")
		if !fake.fatalfCalled {
			t.Fatalf("expected Fatalf to be called")
		}
		if !fake.helperCalled {
			t.Errorf("expected Helper() to be called")
		}
		if !strings.Contains(fake.fatalMsg, "alert") || !strings.Contains(fake.fatalMsg, "bob@example.com") {
			t.Errorf("expected fatal message to mention kind and address, got: %s", fake.fatalMsg)
		}
	})

	t.Run("failure lists kinds and addresses but never bodies", func(t *testing.T) {
		outbox := messagestest.New()
		ctx := context.Background()

		secretBody := "SECRET_TOKEN_XYZ_12345"
		secretHTML := "<h1>Confidential HTML Content</h1>"
		secretSubject := "Secret Subject"
		secretDataVal := "secret-payload-data"

		env := messages.Envelope{
			ID:      "id-secret",
			Kind:    "auth.token",
			To:      messages.Recipient{Channel: messages.Email, Address: "user@example.com"},
			Subject: secretSubject,
			Text:    secretBody,
			HTML:    secretHTML,
			Data:    map[string]string{"secretKey": secretDataVal},
		}
		if err := outbox.Deliver(ctx, env); err != nil {
			t.Fatalf("Deliver: %v", err)
		}

		fake := &fakeTB{TB: t}
		messagestest.AssertSent(fake, outbox, "different.kind", "other@example.com")
		if !fake.fatalfCalled {
			t.Fatalf("expected Fatalf to be called")
		}
		if !fake.helperCalled {
			t.Errorf("expected Helper() to be called")
		}

		// Verify kinds and addresses are listed
		if !strings.Contains(fake.fatalMsg, "auth.token") {
			t.Errorf("expected fatal message to list delivered kind 'auth.token', got: %s", fake.fatalMsg)
		}
		if !strings.Contains(fake.fatalMsg, "user@example.com") {
			t.Errorf("expected fatal message to list delivered address 'user@example.com', got: %s", fake.fatalMsg)
		}

		// Verify bodies, subjects, HTML, and data are NEVER included
		if strings.Contains(fake.fatalMsg, secretBody) {
			t.Errorf("fatal message leaked Text body: %s", fake.fatalMsg)
		}
		if strings.Contains(fake.fatalMsg, secretHTML) {
			t.Errorf("fatal message leaked HTML body: %s", fake.fatalMsg)
		}
		if strings.Contains(fake.fatalMsg, secretSubject) {
			t.Errorf("fatal message leaked Subject: %s", fake.fatalMsg)
		}
		if strings.Contains(fake.fatalMsg, secretDataVal) {
			t.Errorf("fatal message leaked Data: %s", fake.fatalMsg)
		}
	})

	t.Run("failure on nil outbox", func(t *testing.T) {
		fake := &fakeTB{TB: t}
		messagestest.AssertSent(fake, nil, "k", "a")
		if !fake.fatalfCalled {
			t.Fatalf("expected Fatalf on nil outbox")
		}
		if !fake.helperCalled {
			t.Errorf("expected Helper() to be called")
		}
	})
}

func TestOutboxFailAndDeliver(t *testing.T) {
	outbox := messagestest.New()
	ctx := context.Background()
	env := messages.Envelope{
		ID:   "env-1",
		Kind: "k1",
		To:   messages.Recipient{Channel: messages.Email, Address: "test@example.com"},
	}

	testErr := errors.New("simulated network failure")
	outbox.Fail(testErr)

	// First Deliver should return and consume the queued error
	err1 := outbox.Deliver(ctx, env)
	if !errors.Is(err1, testErr) {
		t.Fatalf("expected testErr, got %v", err1)
	}

	// Subsequent Deliver should succeed because error was consumed
	err2 := outbox.Deliver(ctx, env)
	if err2 != nil {
		t.Fatalf("expected second Deliver to succeed, got %v", err2)
	}
	if len(outbox.Sent()) != 1 {
		t.Fatalf("expected 1 sent envelope, got %d", len(outbox.Sent()))
	}

	// Fail(err) followed by Fail(nil) clears the error before Deliver
	outbox.Fail(testErr)
	outbox.Fail(nil)
	err3 := outbox.Deliver(ctx, env)
	if err3 != nil {
		t.Fatalf("expected Deliver after Fail(nil) to succeed, got %v", err3)
	}
	if len(outbox.Sent()) != 2 {
		t.Fatalf("expected 2 sent envelopes, got %d", len(outbox.Sent()))
	}
}

func TestOutboxSentDeepCopy(t *testing.T) {
	outbox := messagestest.New()
	ctx := context.Background()

	originalData := map[string]string{"foo": "bar", "status": "active"}
	env := messages.Envelope{
		ID:   "env-copy",
		Kind: "test.copy",
		To:   messages.Recipient{Channel: messages.Push, Address: "push-token"},
		Data: originalData,
	}

	if err := outbox.Deliver(ctx, env); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	// Mutate input envelope data after delivery; outbox should be unaffected
	originalData["foo"] = "modified_input"

	sent1 := outbox.Sent()
	if len(sent1) != 1 {
		t.Fatalf("expected 1 sent, got %d", len(sent1))
	}
	if sent1[0].Data["foo"] != "bar" {
		t.Errorf("Deliver did not defensively copy input Data, got %s", sent1[0].Data["foo"])
	}

	// Mutate returned slice data; outbox should be unaffected
	sent1[0].Data["foo"] = "modified_output"

	sent2 := outbox.Sent()
	if sent2[0].Data["foo"] != "bar" {
		t.Errorf("Sent() did not return defensive deep copy of Data, got %s", sent2[0].Data["foo"])
	}
}

func TestClockAdvancing(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 14, 0, 0, 0, time.UTC)
	clk := messagestest.NewClock(t0)

	if !clk.Now().Equal(t0) {
		t.Fatalf("expected %v, got %v", t0, clk.Now())
	}

	clk.Advance(30 * time.Minute)
	expected := t0.Add(30 * time.Minute)
	if !clk.Now().Equal(expected) {
		t.Fatalf("expected %v, got %v", expected, clk.Now())
	}

	clk.Advance(2 * time.Hour)
	expected = expected.Add(2 * time.Hour)
	if !clk.Now().Equal(expected) {
		t.Fatalf("expected %v, got %v", expected, clk.Now())
	}
}

func TestFlushFailure(t *testing.T) {
	db := openTestDB(t)
	tr := i18ntest.New(t, i18n.Locale{Code: "en"})
	cfg := defaultTestConfig()
	outbox := messagestest.New()

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, outbox),
	)
	if err != nil {
		t.Fatalf("messages.New: %v", err)
	}

	// Test Flush with cancelled context
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	fake := &fakeContextTB{
		fakeTB: fakeTB{TB: t},
		ctx:    canceledCtx,
	}

	messagestest.Flush(fake, m)
	if !fake.fatalCalled {
		t.Fatalf("expected Flush to call t.Fatal on cancelled context")
	}
	if !fake.helperCalled {
		t.Errorf("expected Helper() to be called")
	}
}

func TestConcurrencyRace(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	clk := messagestest.NewClock(t0)
	outbox := messagestest.New()

	const workers = 8
	const iterations = 50

	var wg sync.WaitGroup

	// Concurrent Clock readers and advancers
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				if id%2 == 0 {
					clk.Advance(time.Second)
				} else {
					_ = clk.Now()
				}
			}
		}(i)
	}

	// Concurrent Outbox Deliver, Sent, Fail
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := context.Background()
			for j := 0; j < iterations; j++ {
				switch j % 3 {
				case 0:
					_ = outbox.Deliver(ctx, messages.Envelope{
						ID:   messages.ID(fmt.Sprintf("id-%d-%d", id, j)),
						Kind: "concurrent",
						To:   messages.Recipient{Channel: messages.Email, Address: "race@example.com"},
						Data: map[string]string{"worker": fmt.Sprintf("%d", id)},
					})
				case 1:
					_ = outbox.Sent()
				case 2:
					if j%6 == 2 {
						outbox.Fail(errors.New("transient race err"))
					} else {
						outbox.Fail(nil)
					}
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestEndToEnd(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := messagestest.NewClock(t0)
	outbox := messagestest.New()

	db := openTestDB(t)
	tr := i18ntest.New(t, i18n.Locale{Code: "en"})
	cfg := defaultTestConfig()

	m, err := messages.New(db, cfg, tr,
		messages.WithClock(clk.Now),
		messages.WithTransport(messages.Email, outbox),
	)
	if err != nil {
		t.Fatalf("messages.New: %v", err)
	}

	kind := messages.Declare(messages.Spec[string]{
		Key:      "e2e.notice",
		Channels: messages.Email,
		Subject: func(ctx context.Context, d string) string {
			return "Notice for " + d
		},
		Text: func(ctx context.Context, d string) string {
			return "Hello " + d + ", this is a scheduled notice."
		},
	})

	ctx := context.Background()

	// 1. Send with NotBefore scheduled 10 minutes into the future
	sendNotBefore := clk.Now().Add(10 * time.Minute)
	msg := kind.With("Alice").NotBefore(sendNotBefore)

	id1, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "alice@example.com",
	}, msg)
	if err != nil {
		t.Fatalf("m.Send: %v", err)
	}

	// 2. Flush before NotBefore has passed; outbox must receive nothing yet
	messagestest.Flush(t, m)
	if len(outbox.Sent()) != 0 {
		t.Fatalf("expected 0 envelopes before NotBefore, got %d", len(outbox.Sent()))
	}

	// 3. Advance past NotBefore and Flush
	clk.Advance(15 * time.Minute)
	messagestest.Flush(t, m)

	// 4. Assert delivered using messagestest.AssertSent
	delivered := messagestest.AssertSent(t, outbox, "e2e.notice", "alice@example.com")
	if delivered.ID != id1 {
		t.Errorf("expected delivered envelope ID %s, got %s", id1, delivered.ID)
	}
	if delivered.Subject != "Notice for Alice" {
		t.Errorf("expected Subject 'Notice for Alice', got %q", delivered.Subject)
	}
	if delivered.Text != "Hello Alice, this is a scheduled notice." {
		t.Errorf("expected Text 'Hello Alice, this is a scheduled notice.', got %q", delivered.Text)
	}

	// 5. Fail then Permanent error path producing a Failed Record
	permErr := messages.Permanent(errors.New("mailbox does not exist permanently"))
	outbox.Fail(permErr)

	id2, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "bob@example.com",
	}, kind.With("Bob"))
	if err != nil {
		t.Fatalf("m.Send id2: %v", err)
	}

	messagestest.Flush(t, m)

	rec, err := m.Record(ctx, id2)
	if err != nil {
		t.Fatalf("m.Record: %v", err)
	}
	if rec.State != messages.Failed {
		t.Fatalf("expected Record State %q, got %q", messages.Failed, rec.State)
	}
}
