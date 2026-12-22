package inbox_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/epistemer/messages"
	"github.com/epistemer/messages/inbox"
	"github.com/epistemer/messages/messagestest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.etcd.io/bbolt"
)

// url is the server the database tests use; they skip without it. CI sets
// it on Linux.
var url = os.Getenv("MESSAGES_TEST_DATABASE_URL")

// db returns a pool on a new database holding Schema, dropped at cleanup.
func db(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if url == "" {
		t.Skip("MESSAGES_TEST_DATABASE_URL isn't set")
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	b := make([]byte, 6)
	rand.Read(b)
	name := "inbox_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(context.Background(), url)
		if err != nil {
			return
		}
		defer c.Close(context.Background())
		c.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
	})
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	cfg.MaxConns = 16
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(ctx, inbox.Schema); err != nil {
		t.Fatal(err)
	}
	return pool
}

// lang stands in for i18n's locale in the context: what a kind renders with.
type langKey struct{}

func in(ctx context.Context, lang string) context.Context {
	return context.WithValue(ctx, langKey{}, lang)
}

func lang(ctx context.Context) string {
	l, _ := ctx.Value(langKey{}).(string)
	return l
}

// rightToLeft starts the other language's title: the first letters of Unicode's
// Arabic block.
var rightToLeft = func() string {
	var letters []rune
	for r := rune(unicode.Arabic.R16[0].Lo); len(letters) < 5; r++ {
		if unicode.IsLetter(r) {
			letters = append(letters, r)
		}
	}
	return string(letters) + " "
}()

type shipped struct {
	Order string `json:"order"`
}

var (
	Shipped = inbox.Declare(inbox.Spec[shipped]{
		Key: "test.shipped",
		Title: func(ctx context.Context, d shipped) string {
			if lang(ctx) == "ar" {
				return rightToLeft + d.Order
			}
			return "Order " + d.Order + " has shipped"
		},
		Text: func(ctx context.Context, d shipped) string { return "text " + d.Order },
		Link: func(ctx context.Context, d shipped) string { return "/orders/" + d.Order },
	})

	Note = inbox.Declare(inbox.Spec[string]{
		Key:   "test.note",
		Title: func(ctx context.Context, s string) string { return s },
	})

	// Paid also goes out by email and SMS, through messages.
	PaidMessage = messages.Declare(messages.Spec[string]{
		Key:      "test.paid",
		Channels: messages.Email | messages.SMS,
		Subject:  func(ctx context.Context, id string) string { return "Paid " + id },
		Text:     func(ctx context.Context, id string) string { return "Payment " + id + " is in." },
	})
	Paid = inbox.Declare(inbox.Spec[string]{
		Key:      "test.paid",
		Title:    func(ctx context.Context, id string) string { return "Paid " + id },
		Also:     PaidMessage.With,
		Channels: messages.Email | messages.SMS,
	})
)

var (
	ada = inbox.Receiver{Type: "customer", ID: "1"}
	bob = inbox.Receiver{Type: "customer", ID: "2"}
)

// put puts n for to in a transaction of its own and commits it.
func put(t *testing.T, pool *pgxpool.Pool, box *inbox.Box, to inbox.Receiver, n inbox.Notice) int64 {
	t.Helper()
	var id int64
	err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		var err error
		id, err = box.Put(t.Context(), tx, to, n)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPutCommitsWithTheEvent(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()

	// The event rolls back: its notice goes with it.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Put(ctx, tx, ada, Shipped.With(shipped{"A1"})); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := box.Unread(ctx, pool, ada); n != 0 {
		t.Fatalf("Unread after rollback = %d, want 0", n)
	}

	put(t, pool, box, ada, Shipped.With(shipped{"A2"}))
	list, err := box.List(ctx, pool, ada, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Title != "Order A2 has shipped" {
		t.Fatalf("List = %+v, want the committed notice only", list)
	}
}

func TestListRendersInTheReadersLanguage(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	put(t, pool, box, ada, Shipped.With(shipped{"A1"}))

	en, err := box.List(in(t.Context(), "en"), pool, ada, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	ar, err := box.List(in(t.Context(), "ar"), pool, ada, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if en[0].Title != "Order A1 has shipped" || ar[0].Title != rightToLeft+"A1" {
		t.Fatalf("titles %q, %q: the same notice should render in each reader's language", en[0].Title, ar[0].Title)
	}
	if e := en[0]; e.Kind != "test.shipped" || e.Text != "text A1" || e.Link != "/orders/A1" || e.Err != nil || e.Read() {
		t.Fatalf("entry = %+v", e)
	}
}

func TestListPagesNewestFirst(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	var ids []int64
	for _, s := range []string{"one", "two", "three", "four", "five"} {
		ids = append(ids, put(t, pool, box, ada, Note.With(s)))
	}
	put(t, pool, box, bob, Note.With("bob's"))

	var got []string
	before := int64(0)
	for {
		page, err := box.List(t.Context(), pool, ada, before, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		if len(page) > 2 {
			t.Fatalf("page of %d, want at most 2", len(page))
		}
		for _, e := range page {
			got = append(got, e.Title)
		}
		before = page[len(page)-1].ID
	}
	if strings.Join(got, ",") != "five,four,three,two,one" {
		t.Fatalf("pages = %v, want ada's notices newest first", got)
	}
	if page, _ := box.List(t.Context(), pool, ada, ids[1], 0); len(page) != 1 || page[0].Title != "one" {
		t.Fatalf("List before %d = %+v", ids[1], page)
	}
}

func TestReading(t *testing.T) {
	pool := db(t)
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	box := inbox.New(inbox.WithClock(func() time.Time { return now }))
	ctx := t.Context()
	a := put(t, pool, box, ada, Note.With("a"))
	put(t, pool, box, ada, Note.With("b"))
	put(t, pool, box, ada, Note.With("c"))
	b := put(t, pool, box, bob, Note.With("bob's"))

	if n, err := box.Unread(ctx, pool, ada); err != nil || n != 3 {
		t.Fatalf("Unread = %d, %v; want 3", n, err)
	}
	now = now.Add(time.Hour)
	if err := box.MarkRead(ctx, pool, ada, a); err != nil {
		t.Fatal(err)
	}
	first := now
	now = now.Add(time.Hour)
	if err := box.MarkRead(ctx, pool, ada, a); err != nil {
		t.Fatalf("marking it again: %v", err)
	}
	// Ada can't mark Bob's, and Bob's stays unread.
	if err := box.MarkRead(ctx, pool, ada, b); !errors.Is(err, inbox.ErrNotFound) {
		t.Fatalf("MarkRead of another's notice = %v, want ErrNotFound", err)
	}
	if err := box.MarkRead(ctx, pool, ada, 1<<40); !errors.Is(err, inbox.ErrNotFound) {
		t.Fatalf("MarkRead of no notice = %v, want ErrNotFound", err)
	}
	if n, _ := box.Unread(ctx, pool, bob); n != 1 {
		t.Fatalf("Bob's Unread = %d, want 1", n)
	}
	list, _ := box.List(ctx, pool, ada, 0, 0)
	for _, e := range list {
		if e.ID == a && !e.ReadAt.Equal(first) {
			t.Fatalf("ReadAt = %v, want the first marking, %v", e.ReadAt, first)
		}
		if !e.At.Equal(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)) {
			t.Fatalf("At = %v, want the clock's time", e.At)
		}
	}
	if n, err := box.MarkAllRead(ctx, pool, ada); err != nil || n != 2 {
		t.Fatalf("MarkAllRead = %d, %v; want 2", n, err)
	}
	if n, _ := box.Unread(ctx, pool, ada); n != 0 {
		t.Fatalf("Unread after MarkAllRead = %d", n)
	}
	if n, _ := box.Unread(ctx, pool, bob); n != 1 {
		t.Fatalf("MarkAllRead reached Bob: Unread = %d", n)
	}
}

func TestErase(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	put(t, pool, box, ada, Note.With("a"))
	put(t, pool, box, ada, Paid.With("P1"))
	put(t, pool, box, bob, Note.With("b"))
	if n, err := box.Erase(t.Context(), pool, ada); err != nil || n != 2 {
		t.Fatalf("Erase = %d, %v; want 2", n, err)
	}
	if list, _ := box.List(t.Context(), pool, ada, 0, 0); len(list) != 0 {
		t.Fatalf("Ada's list after Erase = %+v", list)
	}
	if list, _ := box.List(t.Context(), pool, bob, 0, 0); len(list) != 1 {
		t.Fatalf("Erase reached Bob: %+v", list)
	}
}

func TestUnknownKindSparesTheList(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	put(t, pool, box, ada, Note.With("kept"))
	if _, err := pool.Exec(t.Context(), `insert into inbox (receiver_type, receiver_id, kind, data, at)
		values ('customer', '1', 'test.gone', '{}', now()), ('customer', '1', 'test.note', '{"not":"a string"}', now())`); err != nil {
		t.Fatal(err)
	}
	list, err := box.List(t.Context(), pool, ada, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Fatalf("List = %+v, want 3 entries", list)
	}
	if !strings.Contains(list[0].Err.Error(), "decode") || list[0].Title != "" {
		t.Fatalf("data that no longer fits: %+v", list[0])
	}
	if !errors.Is(list[1].Err, inbox.ErrUnknownKind) || list[1].Title != "" {
		t.Fatalf("an undeclared kind: %+v", list[1])
	}
	if list[2].Err != nil || list[2].Title != "kept" {
		t.Fatalf("the good notice: %+v", list[2])
	}
}

func TestRefusals(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	for _, r := range []inbox.Receiver{{}, {Type: "customer"}, {ID: "1"}, {Type: "cus\x85tomer", ID: "1"}, {Type: "customer", ID: strings.Repeat("9", 201)}} {
		if _, err := box.Unread(ctx, pool, r); !errors.Is(err, inbox.ErrReceiver) {
			t.Errorf("Unread(%q) = %v, want ErrReceiver", r, err)
		}
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := box.Put(ctx, tx, ada, inbox.Notice{}); !errors.Is(err, inbox.ErrNotice) {
			t.Errorf("Put of a zero Notice = %v, want ErrNotice", err)
		}
		if _, err := box.Put(ctx, tx, inbox.Receiver{}, Note.With("x")); !errors.Is(err, inbox.ErrReceiver) {
			t.Errorf("Put to no one = %v, want ErrReceiver", err)
		}
		if _, err := box.Put(ctx, tx, ada, Bad.With(make(chan int))); err == nil || !strings.Contains(err.Error(), "encode") {
			t.Errorf("Put of data JSON can't hold = %v, want an encode error", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

var Bad = inbox.Declare(inbox.Spec[chan int]{
	Key:   "test.bad",
	Title: func(context.Context, chan int) string { return "" },
})

func TestDeclarePanics(t *testing.T) {
	title := func(context.Context, string) string { return "" }
	for name, spec := range map[string]inbox.Spec[string]{
		"no key":            {Title: title},
		"no title":          {Key: "test.p1"},
		"a declared key":    {Key: "test.note", Title: title},
		"also, no channels": {Key: "test.p2", Title: title, Also: PaidMessage.With},
		"channels, no also": {Key: "test.p3", Title: title, Channels: messages.Email},
		"a strange channel": {Key: "test.p4", Title: title, Also: PaidMessage.With, Channels: 1 << 7},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("Declare didn't panic")
				}
			}()
			inbox.Declare(spec)
		})
	}
}

type config struct{}

func (config) MessagesRetryAttempts() int            { return 3 }
func (config) MessagesRetryMaxAge() time.Duration    { return time.Hour }
func (config) MessagesAttemptTimeout() time.Duration { return 10 * time.Second }
func (config) MessagesRetention() time.Duration      { return time.Hour }
func (config) MessagesMaxSize() int                  { return 1 << 20 }
func (config) MessagesEmailFromAddress() string      { return "shop@example.com" }
func (config) MessagesEmailFromName() string         { return "Shop" }
func (config) MessagesEmailDomain() string           { return "example.com" }

// address is the app's lookup of a receiver's address on a channel.
func address(to inbox.Receiver, ch messages.Channel) string {
	if ch == messages.Email {
		return "c" + to.ID + "@example.com"
	}
	return "+2010000000" + to.ID
}

// sender returns the messages a test relays through, its outboxes, and the
// Send that relays into it.
func sender(t *testing.T) (*messages.Messages, *messagestest.Outbox, inbox.Send) {
	t.Helper()
	bdb, err := bbolt.Open(filepath.Join(t.TempDir(), "messages.db"), 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bdb.Close() })
	out := messagestest.New()
	m, err := messages.New(bdb, config{}, nil,
		messages.WithTransport(messages.Email, out), messages.WithTransport(messages.SMS, out))
	if err != nil {
		t.Fatal(err)
	}
	send := func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		_, err := m.Send(ctx, messages.Recipient{Channel: ch, Address: address(to, ch)}, msg)
		return err
	}
	return m, out, send
}

func TestRelayAfterCommit(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	m, out, send := sender(t)

	// A notice whose transaction hasn't committed isn't relayed.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := box.Put(ctx, tx, ada, Paid.With("P1")); err != nil {
		t.Fatal(err)
	}
	put(t, pool, box, ada, Note.With("nothing to relay"))
	if n, err := box.Relay(ctx, pool, 0, send); err != nil || n != 0 {
		t.Fatalf("Relay before commit = %d, %v; want 0", n, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	put(t, pool, box, bob, Paid.With("P2"))

	if n, err := box.Relay(ctx, pool, 0, send); err != nil || n != 4 {
		t.Fatalf("Relay = %d, %v; want 4 (two notices, two channels)", n, err)
	}
	if n, err := box.Relay(ctx, pool, 0, send); err != nil || n != 0 {
		t.Fatalf("second Relay = %d, %v; want 0", n, err)
	}
	messagestest.Flush(t, m)
	env := messagestest.AssertSent(t, out, "test.paid", "c1@example.com")
	if env.Subject != "Paid P1" {
		t.Fatalf("email subject = %q", env.Subject)
	}
	messagestest.AssertSent(t, out, "test.paid", "+20100000001")
	messagestest.AssertSent(t, out, "test.paid", "c2@example.com")
	messagestest.AssertSent(t, out, "test.paid", "+20100000002")
	if got := len(out.Sent()); got != 4 {
		t.Fatalf("sent %d, want 4", got)
	}
}

func TestRelayKeepsAFailedChannel(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	put(t, pool, box, ada, Paid.With("P1"))

	var calls []messages.Channel
	failSMS := func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		calls = append(calls, ch)
		if ch == messages.SMS {
			return errors.New("no SMS today")
		}
		return nil
	}
	n, err := box.Relay(ctx, pool, 0, failSMS)
	if n != 1 || err == nil || !strings.Contains(err.Error(), "no SMS today") {
		t.Fatalf("Relay = %d, %v; want 1 and the SMS error", n, err)
	}
	calls = nil
	n, err = box.Relay(ctx, pool, 0, func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		calls = append(calls, ch)
		return nil
	})
	if n != 1 || err != nil || len(calls) != 1 || calls[0] != messages.SMS {
		t.Fatalf("retry = %d, %v, %v; want only the SMS", n, err, calls)
	}
}

func TestRelayHandsEachChannelOnce(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	for i := range 20 {
		put(t, pool, box, inbox.Receiver{Type: "customer", ID: string(rune('a' + i))}, Paid.With("P"))
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var total atomic.Int64
	send := func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		time.Sleep(time.Millisecond)
		mu.Lock()
		seen[to.ID+"/"+ch.String()]++
		mu.Unlock()
		return nil
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			n, err := box.Relay(ctx, pool, 100, send)
			if err != nil {
				t.Error(err)
			}
			total.Add(int64(n))
		})
	}
	wg.Wait()
	if total.Load() != 40 || len(seen) != 40 {
		t.Fatalf("relayed %d over %d channels, want 40", total.Load(), len(seen))
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("%s handed over %d times", k, n)
		}
	}
}

func TestRelayReportsAnUnknownKind(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	if _, err := pool.Exec(t.Context(), `insert into inbox (receiver_type, receiver_id, kind, data, relay, at)
		values ('customer', '1', 'test.gone', '{}', 1, now())`); err != nil {
		t.Fatal(err)
	}
	put(t, pool, box, ada, Paid.With("P1"))
	n, err := box.Relay(t.Context(), pool, 0, func(context.Context, inbox.Receiver, messages.Channel, messages.Message) error { return nil })
	if n != 2 || !errors.Is(err, inbox.ErrUnknownKind) {
		t.Fatalf("Relay = %d, %v; want the good notice relayed and ErrUnknownKind", n, err)
	}
}

// Notices that keep failing don't keep newer ones waiting: each Relay call
// goes on after where the last one stopped (review of 2026-12-14).
func TestRelayGoesPastFailingNotices(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	for range 5 {
		put(t, pool, box, bob, Paid.With("stuck"))
	}
	put(t, pool, box, ada, Paid.With("P1"))

	var mu sync.Mutex
	sent := map[string]int{}
	send := func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		if to == bob {
			return errors.New("bob has no address")
		}
		mu.Lock()
		sent[to.ID+"/"+ch.String()]++
		mu.Unlock()
		return nil
	}
	for range 4 {
		if _, err := box.Relay(ctx, pool, 3, send); err == nil {
			t.Fatal("Relay over bob's notices returned no error")
		}
	}
	if len(sent) != 2 {
		t.Fatalf("after four calls of three, ada's notice went out on %v; want email and SMS", sent)
	}
	for k, n := range sent {
		if n != 1 {
			t.Fatalf("%s handed over %d times", k, n)
		}
	}
	// The failing notices are still tried, from the start again.
	var tried int
	if _, err := box.Relay(ctx, pool, 0, func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		tried++
		return nil
	}); err != nil || tried != 10 {
		t.Fatalf("a later Relay tried %d channels, %v; want bob's ten", tried, err)
	}
}

// The largest id there can be is on the first page, as every other is.
func TestTheLastID(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	if _, err := pool.Exec(t.Context(), "alter table inbox alter column id restart with 9223372036854775807"); err != nil {
		t.Fatal(err)
	}
	last := put(t, pool, box, ada, Paid.With("P1"))
	for name, list := range lists(box) {
		if page, err := list(t.Context(), pool, ada, 0, 0); err != nil || len(page) != 1 || page[0].ID != last {
			t.Errorf("%s = %+v, %v; want the notice %d", name, page, err, last)
		}
		if page, err := list(t.Context(), pool, ada, last, 0); err != nil || len(page) != 0 {
			t.Errorf("%s before %d = %+v, %v; want none", name, last, page, err)
		}
	}
}

// Ids are bigint, so a table that outgrows integer still pages and relays.
func TestIDsPastInteger(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	if _, err := pool.Exec(ctx, "alter table inbox alter column id restart with 5000000000"); err != nil {
		t.Fatal(err)
	}
	put(t, pool, box, ada, Paid.With("P1"))
	last := put(t, pool, box, ada, Paid.With("P2"))
	for name, list := range lists(box) {
		page, err := list(ctx, pool, ada, last, 0)
		if err != nil || len(page) != 1 || page[0].Title != "Paid P1" {
			t.Errorf("%s before %d = %+v, %v; want P1", name, last, page, err)
		}
	}

	// One notice a call: the third goes round to the oldest, bounded by the
	// notice the second looked at.
	down := errors.New("no email today")
	for i := range 3 {
		_, err := box.Relay(ctx, pool, 1, func(context.Context, inbox.Receiver, messages.Channel, messages.Message) error {
			return down
		})
		if !errors.Is(err, down) {
			t.Errorf("Relay call %d = %v, want the send's error", i+1, err)
		}
	}
}

// Greeting renders with the lister's language in its title.
var Greeting = inbox.Declare(inbox.Spec[string]{
	Key:   "test.greeting",
	Title: func(ctx context.Context, s string) string { return lang(ctx) + ": " + s },
	Text:  func(ctx context.Context, s string) string { return "text " + s },
	Link:  func(ctx context.Context, s string) string { return "/greetings/" + s },
})

type listFunc = func(context.Context, inbox.Querier, inbox.Receiver, int64, int) ([]inbox.Entry, error)

// lists are the two ways to list, for what holds for both.
func lists(b *inbox.Box) map[string]listFunc {
	return map[string]listFunc{"List": b.List, "ListUnread": b.ListUnread}
}

func titles(list []inbox.Entry) string {
	var out []string
	for _, e := range list {
		out = append(out, e.Title)
	}
	return strings.Join(out, ",")
}

// fill puts n notices for to, titled 1 to n, in one statement.
func fill(t *testing.T, pool *pgxpool.Pool, to inbox.Receiver, n int) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `insert into inbox (receiver_type, receiver_id, kind, data, at)
		select $1, $2, 'test.note', to_jsonb(g::text), now() from generate_series(1, $3::int) g order by g`,
		to.Type, to.ID, n); err != nil {
		t.Fatal(err)
	}
}

func TestListUnreadLeavesOutTheRead(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	put(t, pool, box, ada, Note.With("a"))
	b := put(t, pool, box, ada, Note.With("b"))
	put(t, pool, box, ada, Note.With("c"))
	d := put(t, pool, box, ada, Note.With("d"))
	put(t, pool, box, bob, Note.With("bob's"))
	put(t, pool, box, inbox.Receiver{Type: "staff", ID: ada.ID}, Note.With("the staff's"))
	for _, id := range []int64{b, d} {
		if err := box.MarkRead(ctx, pool, ada, id); err != nil {
			t.Fatal(err)
		}
	}

	page, err := box.ListUnread(ctx, pool, ada, 0, 0)
	if err != nil || titles(page) != "c,a" {
		t.Fatalf("ListUnread = %q, %v; want ada's unread notices newest first", titles(page), err)
	}
	for _, e := range page {
		if e.Read() {
			t.Errorf("entry %+v is read", e)
		}
	}
	if n, err := box.Unread(ctx, pool, ada); err != nil || n != len(page) {
		t.Errorf("Unread = %d, %v; ListUnread listed %d", n, err, len(page))
	}
	if all, err := box.List(ctx, pool, ada, 0, 0); err != nil || titles(all) != "d,c,b,a" {
		t.Errorf("List = %q, %v; want the read ones too", titles(all), err)
	}

	if _, err := box.MarkAllRead(ctx, pool, ada); err != nil {
		t.Fatal(err)
	}
	if page, err := box.ListUnread(ctx, pool, ada, 0, 0); err != nil || len(page) != 0 {
		t.Errorf("after MarkAllRead, ListUnread = %q, %v; want none", titles(page), err)
	}
	if page, err := box.ListUnread(ctx, pool, bob, 0, 0); err != nil || titles(page) != "bob's" {
		t.Errorf("Bob's ListUnread = %q, %v", titles(page), err)
	}
	if _, err := box.Erase(ctx, pool, bob); err != nil {
		t.Fatal(err)
	}
	if page, err := box.ListUnread(ctx, pool, bob, 0, 0); err != nil || len(page) != 0 {
		t.Errorf("after Erase, Bob's ListUnread = %q, %v; want none", titles(page), err)
	}
}

// Read notices between the unread ones don't shorten a page.
func TestListUnreadFillsItsPages(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	fill(t, pool, ada, 40)
	if _, err := pool.Exec(ctx, "update inbox set read_at = now() where (data #>> '{}')::int % 5 <> 0"); err != nil {
		t.Fatal(err)
	}
	var pages []string
	for before := int64(0); len(pages) < 10; { // a page that repeats would go on for ever
		page, err := box.ListUnread(ctx, pool, ada, before, 3)
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		pages = append(pages, titles(page))
		before = page[len(page)-1].ID
	}
	if got := strings.Join(pages, " "); got != "40,35,30 25,20,15 10,5" {
		t.Fatalf("pages = %q, want full pages of three", got)
	}
}

// A reader opens notices while they page: the ones they mark, the page's last
// among them, move no other notice in or out of the next page.
func TestListUnreadPagesWhileReading(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	ctx := t.Context()
	fill(t, pool, ada, 8)
	first, err := box.ListUnread(ctx, pool, ada, 0, 3)
	if err != nil || titles(first) != "8,7,6" {
		t.Fatalf("first page = %q, %v", titles(first), err)
	}
	last := first[len(first)-1].ID
	next, err := box.ListUnread(ctx, pool, ada, last, 1)
	if err != nil || titles(next) != "5" {
		t.Fatalf("after the first page = %q, %v", titles(next), err)
	}
	for _, id := range []int64{first[0].ID, last, next[0].ID} { // 8, 6 and, not yet listed, 5
		if err := box.MarkRead(ctx, pool, ada, id); err != nil {
			t.Fatal(err)
		}
	}
	put(t, pool, box, ada, Note.With("new"))
	second, err := box.ListUnread(ctx, pool, ada, last, 3)
	if err != nil || titles(second) != "4,3,2" {
		t.Fatalf("second page = %q, %v; want 4,3,2", titles(second), err)
	}
	third, err := box.ListUnread(ctx, pool, ada, second[2].ID, 3)
	if err != nil || titles(third) != "1" {
		t.Fatalf("third page = %q, %v; want 1", titles(third), err)
	}
}

// While nothing is read the two lists are the same, whatever they're asked:
// the page size, where it starts, the rendering, and a notice that can't be
// rendered.
func TestListUnreadIsList(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	fill(t, pool, ada, inbox.MaxLimit)
	put(t, pool, box, ada, Greeting.With("hello"))
	if _, err := pool.Exec(t.Context(), `insert into inbox (receiver_type, receiver_id, kind, data, at)
		values ('customer', '1', 'test.gone', '{}', now()), ('customer', '1', 'test.note', '{"not":"a string"}', now())`); err != nil {
		t.Fatal(err)
	}
	ctx := in(t.Context(), "fr")
	all, err := box.List(ctx, pool, ada, 0, 4)
	if err != nil {
		t.Fatal(err)
	}
	if e := all[2]; e.Title != "fr: hello" || e.Text != "text hello" || e.Link != "/greetings/hello" {
		t.Fatalf("entry = %+v", e)
	}
	if all[0].Err == nil || !errors.Is(all[1].Err, inbox.ErrUnknownKind) {
		t.Fatalf("Errs = %v, %v", all[0].Err, all[1].Err)
	}
	oldest := all[3].ID - inbox.MaxLimit + 1
	for _, c := range []struct {
		before int64
		limit  int
		want   int
	}{
		{0, 0, inbox.DefaultLimit},
		{-1, -1, inbox.DefaultLimit},
		{0, 1, 1},
		{0, inbox.MaxLimit, inbox.MaxLimit},
		{0, inbox.MaxLimit + 1, inbox.MaxLimit},
		{all[0].ID, 2, 2},
		{math.MaxInt64, 3, 3},
		{oldest + 1, 5, 1},
		{oldest, 5, 0},
		{1, 5, 0},
	} {
		want, err := box.List(ctx, pool, ada, c.before, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		got, err := box.ListUnread(ctx, pool, ada, c.before, c.limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != c.want {
			t.Errorf("before %d, limit %d: %d entries, want %d", c.before, c.limit, len(got), c.want)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("before %d, limit %d: ListUnread and List differ", c.before, c.limit)
		}
	}
}

func TestListsOfAnEmptyBox(t *testing.T) {
	pool := db(t)
	box := inbox.New()
	put(t, pool, box, bob, Note.With("bob's"))
	for name, list := range lists(box) {
		if page, err := list(t.Context(), pool, ada, 0, 0); err != nil || page != nil {
			t.Errorf("%s of an empty box = %+v, %v; want nil, nil", name, page, err)
		}
	}
}

func TestListsRefuse(t *testing.T) {
	box := inbox.New()
	for name, list := range lists(box) {
		for _, r := range []inbox.Receiver{{}, {Type: "customer"}, {ID: "1"}, {Type: "cus\x85tomer", ID: "1"}, {Type: "customer", ID: strings.Repeat("9", 201)}} {
			// Without a Querier: nothing is asked of the database.
			if page, err := list(t.Context(), nil, r, 0, 0); !errors.Is(err, inbox.ErrReceiver) || page != nil {
				t.Errorf("%s(%q) = %+v, %v; want ErrReceiver", name, r, page, err)
			}
		}
	}
}

func TestListsReturnTheDatabasesError(t *testing.T) {
	pool := db(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, list := range lists(inbox.New()) {
		page, err := list(ctx, pool, ada, 0, 0)
		if !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "inbox: list: ") || page != nil {
			t.Errorf("%s on a cancelled context = %+v, %v; want inbox: list: context canceled", name, page, err)
		}
	}
}
