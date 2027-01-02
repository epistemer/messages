package messages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

type eraseFixture struct {
	m             *Messages
	db            *bbolt.DB
	clock         *testClock
	tr            *fakeTransport
	rec           *fakeRecorder
	plain, secret *Kind[string]
}

func newEraseFixture(t *testing.T) *eraseFixture {
	t.Helper()
	db, _ := openTestDB(t)
	f := &eraseFixture{db: db, clock: newTestClock(time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)), tr: newFakeTransport(), rec: &fakeRecorder{}}
	text := func(_ context.Context, s string) string { return s }
	f.plain = Declare(Spec[string]{Key: "test.erase", Channels: Email, Subject: text, Text: text})
	f.secret = Declare(Spec[string]{Key: "test.erase_secret", Channels: Email, Secret: true, Subject: text, Text: text})
	var err error
	f.m, err = New(db, defaultTestConfig(), nil, WithClock(f.clock.Now), WithTransport(Email, f.tr), WithRecorder(f.rec),
		WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *eraseFixture) send(t *testing.T, address string, msg Message) ID {
	t.Helper()
	id, err := f.m.Send(t.Context(), Recipient{Channel: Email, Address: address, Name: "Ada Lovelace"}, msg)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (f *eraseFixture) flush(t *testing.T) {
	t.Helper()
	if err := f.m.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func (f *eraseFixture) erase(t *testing.T, subject string, want int) {
	t.Helper()
	if n, err := f.m.Erase(t.Context(), subject); err != nil || n != want {
		t.Errorf("Erase(%q) = %d, %v; want %d", subject, n, err, want)
	}
}

// What the outbox holds of a person: the address, the name and the text while a message waits, and
// the tag alone once it ended, however it ended.
func TestWhatAnEndedMessageLeaves(t *testing.T) {
	f := newEraseFixture(t)
	holds := func(words ...string) (found string) {
		for where, v := range stored(t, f.db) {
			for _, w := range words {
				if strings.Contains(v, w) {
					found += where + " holds " + w + "\n"
				}
			}
		}
		return found
	}
	later := f.clock.Now().Add(time.Hour)
	f.tr.SetFunc(func(_ context.Context, e Envelope) error {
		if e.Text == "refused" {
			return Undeliverable(errors.New("no ada@shop.example here"))
		}
		return nil
	})
	f.send(t, "ada@shop.example", f.plain.With("sent").WithSubject("customer:1"))
	f.send(t, "ada@shop.example", f.plain.With("refused").WithSubject("customer:1"))
	cancelled := f.send(t, "ada@shop.example", f.plain.With("cancelled").NotBefore(later).WithSubject("customer:1"))
	if got := strings.Count(holds("ada@shop.example"), "bodies/"); got != 3 {
		t.Fatalf("%d waiting messages hold the address, want 3", got)
	}
	if err := f.m.Cancel(t.Context(), cancelled); err != nil {
		t.Fatal(err)
	}
	f.flush(t)
	if found := holds("ada@shop.example", "Lovelace", "refused"); found != "" {
		t.Errorf("after they ended:\n%s", found)
	}
	if got := strings.Count(holds("customer:1"), "records/"); got != 3 {
		t.Errorf("%d records hold the tag, want 3", got)
	}
	f.erase(t, "customer:1", 3)
	if found := holds("customer:1"); found != "" {
		t.Errorf("after Erase:\n%s", found)
	}
}

// Erase takes every message of one subject, in every state, and nothing of anybody else.
func TestEraseTakesOneSubjectsMessages(t *testing.T) {
	f := newEraseFixture(t)
	later, end := f.clock.Now().Add(time.Hour), f.clock.Now().Add(10*time.Hour)
	var gone, kept []ID
	for _, k := range []*Kind[string]{f.plain, f.secret} {
		for _, due := range []time.Time{{}, later} {
			gone = append(gone, f.send(t, "ada@shop.example", k.With("ada").NotBefore(due).NotAfter(end).WithSubject("customer:1")))
			kept = append(kept, f.send(t, "bob@shop.example", k.With("bob").NotBefore(due).NotAfter(end).WithSubject("customer:10")),
				f.send(t, "bob@shop.example", k.With("bob").NotBefore(due).NotAfter(end)))
		}
	}
	f.flush(t) // what is due now
	events := len(f.rec.Events())
	f.erase(t, "customer:1", len(gone))
	for _, id := range gone {
		if _, err := f.m.Record(t.Context(), id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Record of an erased message: %v", err)
		}
		if err := f.m.Cancel(t.Context(), id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Cancel of an erased message: %v", err)
		}
	}
	if n := len(f.rec.Events()); n != events {
		t.Errorf("Erase told the recorder of %d messages", n-events)
	}
	f.erase(t, "customer:1", 0) // again

	sent := len(f.tr.Sent())
	f.clock.Advance(2 * time.Hour)
	f.flush(t)
	for _, e := range f.tr.Sent()[sent:] {
		if e.Text != "bob" {
			t.Errorf("a message that was erased while it waited went out: %+v", e)
		}
	}
	for _, id := range kept {
		if r, err := f.m.Record(t.Context(), id); err != nil || r.State != Sent {
			t.Errorf("somebody else's: %+v, %v", r, err)
		}
	}
}

// A message that is being sent may arrive. Whatever the transport answers then, nothing of it
// comes back: no record, no second try, no event.
func TestEraseWhileAMessageIsBeingSent(t *testing.T) {
	for _, answer := range []error{nil, errors.New("try again"), Undeliverable(errors.New("gone"))} {
		f := newEraseFixture(t)
		sending, answerNow := make(chan struct{}), make(chan struct{})
		f.tr.SetFunc(func(context.Context, Envelope) error {
			sending <- struct{}{}
			<-answerNow
			return answer
		})
		for _, k := range []*Kind[string]{f.plain, f.secret} {
			f.send(t, "ada@shop.example", k.With("x").NotAfter(f.clock.Now().Add(time.Hour)).WithSubject("customer:1"))
			done := make(chan error, 1)
			go func() { done <- f.m.Flush(context.Background()) }()
			<-sending
			f.erase(t, "customer:1", 1)
			answerNow <- struct{}{}
			if err := <-done; err != nil {
				t.Error(err)
			}
			f.clock.Advance(time.Minute)
			f.flush(t) // would block on sending if it was tried again
		}
		if all := stored(t, f.db); len(all) != 1 { // meta/version
			t.Errorf("after the answer %v the outbox holds %q", answer, all)
		}
		if ev := f.rec.Events(); len(ev) != 0 {
			t.Errorf("after the answer %v: events %+v", answer, ev)
		}
	}
}

// after is a context that ends once its error was asked for n times.
type after struct {
	context.Context
	n int
}

func (c *after) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

// Erase works through many records a batch at a time. It stops between two when its context ends,
// says how many are gone, and goes on when it is called again.
func TestEraseInBatches(t *testing.T) {
	f := newEraseFixture(t)
	const all = 3*eraseBatch + eraseBatch/2
	now := f.clock.Now()
	if err := f.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket([]byte(defaultBucketName)).Bucket(recordsBucket)
		for i := range all {
			r := Record{ID: ID(fmt.Sprintf("%08x", i)), Kind: "k", Channel: Email, State: Sent, Created: now, Updated: now, Subject: "customer:1"}
			if i%5 == 4 {
				r.Subject = "customer:2"
			}
			if err := putRecord(rb, r); err != nil {
				return err
			}
		}
		// One that decodeRecord refuses still says whose it is.
		return putRecord(rb, Record{ID: "ffffffff", State: "moon", Subject: "customer:1"})
	}); err != nil {
		t.Fatal(err)
	}
	n, err := f.m.Erase(&after{t.Context(), 2}, "customer:1")
	if !errors.Is(err, context.Canceled) || n != 2*eraseBatch*4/5 {
		t.Fatalf("Erase that is stopped after two batches = %d, %v", n, err)
	}
	f.erase(t, "customer:1", all*4/5-n+1)
	left := stored(t, f.db)
	if len(left) != all/5+1 { // and meta/version
		t.Errorf("%d values are left, want those of the other customer", len(left))
	}
	for where, v := range left {
		if strings.Contains(v, "customer:1") {
			t.Errorf("%s is still there", where)
		}
	}
	// As many as two whole batches: the third is empty.
	g := newEraseFixture(t)
	if err := g.db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket([]byte(defaultBucketName)).Bucket(recordsBucket)
		for i := range 2 * eraseBatch {
			if err := putRecord(rb, Record{ID: ID(fmt.Sprintf("%08x", i)), State: Sent, Subject: "customer:1"}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	g.erase(t, "customer:1", 2*eraseBatch)
}

func TestEraseRefuses(t *testing.T) {
	f := newEraseFixture(t)
	f.send(t, "bob@shop.example", f.plain.With("untagged"))
	for _, subject := range []string{"", "a\nb", strings.Repeat("x", MaxSubject+1)} {
		if n, err := f.m.Erase(t.Context(), subject); n != 0 || !errors.Is(err, ErrInvalidSubject) {
			t.Errorf("Erase(%q) = %d, %v", subject, n, err)
		}
	}
	f.send(t, "ada@shop.example", f.secret.With("x").NotAfter(f.clock.Now().Add(time.Hour)).WithSubject("customer:1"))
	ended, end := context.WithCancel(t.Context())
	end()
	if n, err := f.m.Erase(ended, "customer:1"); n != 0 || !errors.Is(err, context.Canceled) {
		t.Errorf("Erase with a context that ended = %d, %v", n, err)
	}
	f.flush(t)
	if n := len(f.tr.Sent()); n != 2 {
		t.Errorf("%d messages went out, want both", n)
	}
}

// bbolt keeps what was deleted in free pages, as for every body, until Compact.
func TestCompactAfterEraseHoldsNothingOfThePerson(t *testing.T) {
	f := newEraseFixture(t)
	for range 50 {
		f.send(t, "ada@shop.example", f.plain.With("for ada").WithSubject("customer:1").NotBefore(f.clock.Now().Add(time.Hour)))
	}
	f.erase(t, "customer:1", 50)
	path := filepath.Join(t.TempDir(), "compact.db")
	dst, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.Compact(dst); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"ada@shop.example", "for ada", "customer:1"} {
		if strings.Contains(string(raw), word) {
			t.Errorf("the compacted file holds %q", word)
		}
	}
}

// Erase beside a running loop and senders, for the race detector: whoever isn't erased gets everything.
func TestEraseBesideRun(t *testing.T) {
	f := newEraseFixture(t)
	ctx, stop := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- f.m.Run(ctx) }()
	const each = 40
	var wg sync.WaitGroup
	for _, who := range []string{"ada", "bob"} {
		for _, k := range []*Kind[string]{f.plain, f.secret} {
			wg.Go(func() {
				for range each {
					if _, err := f.m.Send(ctx, Recipient{Channel: Email, Address: who + "@shop.example"}, k.With(who).NotAfter(f.clock.Now().Add(time.Hour)).WithSubject("customer:"+who)); err != nil {
						t.Error(err)
					}
				}
			})
		}
	}
	wg.Go(func() {
		for range 20 {
			if _, err := f.m.Erase(ctx, "customer:ada"); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
	if _, err := f.m.Erase(ctx, "customer:ada"); err != nil {
		t.Error(err)
	}
	bobs := func() (n int) {
		for _, e := range f.tr.Sent() {
			if e.Text == "bob" {
				n++
			}
		}
		return n
	}
	for range 1000 {
		if bobs() == 2*each {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	if err := <-ran; err != nil {
		t.Error(err)
	}
	if n := bobs(); n != 2*each {
		t.Errorf("bob got %d messages, want %d", n, 2*each)
	}
	for where, v := range stored(t, f.db) {
		if strings.Contains(v, "customer:ada") {
			t.Errorf("%s is of somebody who was erased", where)
		}
	}
}
