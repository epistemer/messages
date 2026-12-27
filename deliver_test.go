package messages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

var (
	deliverNotice = Declare(Spec[string]{
		Key: "test.deliver.notice", Channels: Email | SMS,
		Subject: func(context.Context, string) string { return "Your order" },
		Text:    func(_ context.Context, s string) string { return s },
	})
	deliverSecret = Declare(Spec[string]{
		Key: "test.deliver.secret", Channels: Email, Secret: true,
		Subject: func(context.Context, string) string { return "Your link" },
		Text:    func(_ context.Context, s string) string { return s },
	})
	deliverTwin = Declare(Spec[string]{
		Key: "test.deliver.notice", Channels: Email,
		Subject: func(context.Context, string) string { return "Your order" },
		Text:    func(_ context.Context, s string) string { return s },
	})
	deliverBroken = Declare(Spec[string]{
		Key: "test.deliver.broken", Channels: Email,
		Subject: func(context.Context, string) string { return "Your order" },
		Text:    func(_ context.Context, s string) string { return s },
		HTML: func(context.Context, string) Renderer {
			return RendererFunc(func(context.Context, io.Writer) error { return nil })
		},
	})
	deliverSlow = Declare(Spec[func()]{
		Key: "test.deliver.slow", Channels: Email,
		Subject: func(_ context.Context, meanwhile func()) string { meanwhile(); return "Your order" },
		Text:    func(context.Context, func()) string { return "x" },
	})
)

var ada = Recipient{Channel: Email, Address: "ada@shop.example", Name: "Ada"}

type deliverFixture struct {
	m      *Messages
	db     *bbolt.DB
	clock  *testClock
	log    *bytes.Buffer
	events []Event
	got    []Envelope
	left   []time.Duration // the time each attempt was given
	answer error
}

func newDeliverFixture(t *testing.T) *deliverFixture {
	t.Helper()
	db, _ := openTestDB(t)
	f := &deliverFixture{db: db, clock: newTestClock(time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)), log: &bytes.Buffer{}}
	var err error
	f.m, err = New(db, defaultTestConfig(), newTestTranslator(t),
		WithTransport(Email, TransportFunc(func(ctx context.Context, e Envelope) error {
			f.got = append(f.got, e)
			end, ok := ctx.Deadline()
			if !ok {
				t.Error("an attempt with no deadline")
			}
			f.left = append(f.left, time.Until(end))
			return f.answer
		})),
		WithRecorder(RecorderFunc(func(_ context.Context, e Event) { f.events = append(f.events, e) })),
		WithLogger(slog.New(slog.NewTextHandler(f.log, nil))),
		WithClock(f.clock.Now))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// nothingKept fails t if the outbox holds a message or a Run or Flush would send one.
func (f *deliverFixture) nothingKept(t *testing.T) {
	t.Helper()
	n := len(f.got)
	f.clock.Advance(time.Hour)
	if err := f.m.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.got) != n {
		t.Errorf("Flush sent %d more", len(f.got)-n)
	}
	err := f.db.View(func(tx *bbolt.Tx) error {
		for _, b := range [][]byte{recordsBucket, bodiesBucket} {
			if k, _ := tx.Bucket(f.m.topBucket).Bucket(b).Cursor().First(); k != nil {
				t.Errorf("bucket %s holds %s", b, k)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.m.secrets) != 0 {
		t.Errorf("%d secrets in memory", len(f.m.secrets))
	}
	if len(f.events) != 0 {
		t.Errorf("events: %+v", f.events)
	}
}

func TestDeliverOnceNow(t *testing.T) {
	for name, msg := range map[string]Message{
		"notice": deliverNotice.With("on its way").WithSubject("c-1"),
		"secret": deliverSecret.With("https://shop.example/l/secret-token").NotAfter(time.Date(2026, 12, 26, 9, 15, 0, 0, time.UTC)),
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeliverFixture(t)
			for range 2 {
				if err := f.m.Deliver(context.Background(), ada, msg); err != nil {
					t.Fatal(err)
				}
			}
			if len(f.got) != 2 {
				t.Fatalf("%d envelopes, want one for each call", len(f.got))
			}
			a, b := f.got[0], f.got[1]
			if a.To != ada || a.Kind != msg.key || a.Subject == "" || a.Text == "" || a.Attempt != 1 ||
				a.From.Address != "noreply@confab.example" || a.MessageID != "<"+string(a.ID)+"@mail.confab.example>" || !a.NotAfter.Equal(msg.notAfter) {
				t.Errorf("envelope: %+v", a)
			}
			if a.ID == "" || a.ID == b.ID {
				t.Errorf("IDs %q and %q: want two", a.ID, b.ID)
			}
			f.nothingKept(t)
			if l := f.log.String(); strings.Contains(l, ada.Address) || strings.Contains(l, "secret-token") || strings.Count(l, "messages: delivered") != 2 {
				t.Errorf("log: %s", l)
			}
		})
	}
}

// The transport's answer comes back with its marks, and is nobody else's to act on: no retry, no record, no event.
func TestDeliverReturnsTheAnswer(t *testing.T) {
	cause := errors.New("550 no such user ada@shop.example")
	for name, c := range map[string]struct {
		answer                   error
		permanent, undeliverable bool
		wait                     time.Duration
	}{
		"temporary":     {answer: cause},
		"rate limit":    {answer: RetryAfter(time.Minute, cause), wait: time.Minute},
		"permanent":     {answer: Permanent(cause), permanent: true},
		"undeliverable": {answer: Undeliverable(cause), permanent: true, undeliverable: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDeliverFixture(t)
			f.answer = c.answer
			err := f.m.Deliver(context.Background(), ada, deliverNotice.With("on its way"))
			d, _ := RetryDelay(err)
			if !errors.Is(err, cause) || IsPermanent(err) != c.permanent || IsUndeliverable(err) != c.undeliverable || d != c.wait {
				t.Errorf("Deliver = %v (permanent %v, undeliverable %v, wait %v)", err, IsPermanent(err), IsUndeliverable(err), d)
			}
			if len(f.got) != 1 {
				t.Errorf("%d attempts", len(f.got))
			}
			f.nothingKept(t)
			if l := f.log.String(); strings.Contains(l, ada.Address) || strings.Contains(l, "no such user") || !strings.Contains(l, "messages: delivery failed") {
				t.Errorf("log: %s", l)
			}
		})
	}
}

// What is refused before it is sent is Permanent when repeating it changes nothing, and still says what it is.
func TestDeliverRefusals(t *testing.T) {
	f := newDeliverFixture(t)
	now := f.clock.Now()
	ctx := context.Background()
	if err := f.m.Deliver(ctx, ada, deliverNotice.With("first")); err != nil {
		t.Fatal(err)
	}
	f.got = nil
	ended, cancel := context.WithCancel(ctx)
	cancel()
	for name, c := range map[string]struct {
		ctx       context.Context
		to        Recipient
		msg       Message
		want      error
		permanent bool
	}{
		"address":          {ctx, Recipient{Channel: Email, Address: "Ada <ada@shop.example>"}, deliverNotice.With("x"), ErrInvalidAddress, true},
		"channel":          {ctx, Recipient{Channel: SMS, Address: "+4915112345678"}, deliverSecret.With("x"), ErrChannelNotAllowed, true},
		"control byte":     {ctx, Recipient{Channel: Email, Address: ada.Address, Name: "a\r\nBcc: b"}, deliverNotice.With("x"), ErrControlChar, true},
		"too large":        {ctx, ada, deliverNotice.With(strings.Repeat("x", 300_000)), ErrTooLarge, true},
		"tag":              {ctx, ada, deliverNotice.With("x").WithSubject("a\nb"), ErrInvalidSubject, true},
		"no deadline":      {ctx, ada, deliverSecret.With("x"), ErrMissingDeadline, true},
		"too late":         {ctx, ada, deliverSecret.With("x").NotAfter(now), ErrInvalidWindow, true},
		"too early":        {ctx, ada, deliverNotice.With("x").NotBefore(now.Add(time.Second)), ErrInvalidWindow, true},
		"key used twice":   {ctx, ada, deliverTwin.With("x"), ErrDuplicateKind, true},
		"no transport":     {ctx, Recipient{Channel: SMS, Address: "+4915112345678"}, deliverNotice.With("x"), ErrNoTransport, false},
		"renderer":         {ctx, ada, deliverBroken.With("x"), ErrRender, false},
		"context is ended": {ended, ada, deliverNotice.With("x"), context.Canceled, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := f.m.Deliver(c.ctx, c.to, c.msg)
			if !errors.Is(err, c.want) || IsPermanent(err) != c.permanent {
				t.Errorf("Deliver = %v, permanent %v; want %v, %v", err, IsPermanent(err), c.want, c.permanent)
			}
		})
	}
	if len(f.got) != 0 {
		t.Errorf("a refused message was sent: %+v", f.got)
	}
	// NotBefore that has passed is no obstacle.
	if err := f.m.Deliver(ctx, ada, deliverNotice.With("x").NotBefore(now)); err != nil {
		t.Errorf("NotBefore now: %v", err)
	}
}

// The window is judged when it matters: a NotBefore still ahead before anything is rendered, and a NotAfter again
// when the message is about to be sent.
func TestDeliverWindow(t *testing.T) {
	f := newDeliverFixture(t)
	rendered := false
	err := f.m.Deliver(context.Background(), ada, deliverSlow.With(func() { rendered = true }).NotBefore(f.clock.Now().Add(time.Second)))
	if !errors.Is(err, ErrInvalidWindow) || !IsPermanent(err) || rendered {
		t.Errorf("too early: %v, permanent %v, rendered %v", err, IsPermanent(err), rendered)
	}
	err = f.m.Deliver(context.Background(), ada, deliverSlow.With(func() { f.clock.Advance(time.Minute) }).NotAfter(f.clock.Now().Add(time.Second)))
	if !errors.Is(err, ErrInvalidWindow) || !IsPermanent(err) {
		t.Errorf("too late once rendered: %v, permanent %v", err, IsPermanent(err))
	}
	if len(f.got) != 0 {
		t.Errorf("sent %d", len(f.got))
	}
}

// An attempt ends with attempt_timeout, and earlier when NotAfter or ctx does.
func TestDeliverTimeout(t *testing.T) {
	f := newDeliverFixture(t) // attempt_timeout is 10 s
	short, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for i, c := range []struct {
		ctx  context.Context
		msg  Message
		want time.Duration
	}{
		{context.Background(), deliverNotice.With("x"), 10 * time.Second},
		{context.Background(), deliverNotice.With("x").NotAfter(f.clock.Now().Add(5 * time.Second)), 5 * time.Second},
		{context.Background(), deliverNotice.With("x").NotAfter(f.clock.Now().Add(time.Hour)), 10 * time.Second},
		{short, deliverNotice.With("x"), 2 * time.Second},
	} {
		if err := f.m.Deliver(c.ctx, ada, c.msg); err != nil {
			t.Fatal(err)
		}
		if d := c.want - f.left[i]; d < 0 || d > time.Second {
			t.Errorf("case %d: the attempt had %v, want about %v", i, f.left[i], c.want)
		}
	}
}

// Deliver works beside a running loop, and doesn't wait for what the loop is sending.
func TestDeliverBesideRun(t *testing.T) {
	db, _ := openTestDB(t)
	started, release := make(chan struct{}), make(chan struct{})
	m, err := New(db, defaultTestConfig(), nil, WithTransport(Email, TransportFunc(func(_ context.Context, e Envelope) error {
		if e.Text == "slow" {
			close(started)
			<-release
		}
		return nil
	})), WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	if _, err := m.Send(ctx, ada, deliverNotice.With("slow")); err != nil {
		t.Fatal(err)
	}
	<-started
	errs := make(chan error, 8)
	for i := range cap(errs) {
		go func() { errs <- m.Deliver(ctx, ada, deliverNotice.With(fmt.Sprint(i))) }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	close(release)
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
