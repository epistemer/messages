// Command outboxv020 writes ../outbox-v0.2.0.json: the raw values that
// messages v0.2.0, the last release with a JSON outbox, stored in bbolt for
// one message in each state the outbox can hold. migrate_test.go loads them
// into a fresh bbolt file and checks that New upgrades them (ADR 0006).
//
// It is a module of its own so that it can require messages v0.2.0. Run it
// from this directory:
//
//	go run . > ../outbox-v0.2.0.json
//
// IDs are random, so every run writes different bytes; the test reads the
// IDs from the file's "cases".
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/epistemer/messages"
	"go.etcd.io/bbolt"
)

type config struct{}

func (config) MessagesRetryAttempts() int            { return 5 }
func (config) MessagesRetryMaxAge() time.Duration    { return 24 * time.Hour }
func (config) MessagesAttemptTimeout() time.Duration { return 30 * time.Second }
func (config) MessagesRetention() time.Duration      { return 7 * 24 * time.Hour }
func (config) MessagesMaxSize() int                  { return 64 << 10 }
func (config) MessagesEmailFromAddress() string      { return "noreply@confab.example" }
func (config) MessagesEmailFromName() string         { return "Confab" }
func (config) MessagesEmailDomain() string           { return "" }

// fixture is the file's shape. Values are strings so they keep v0.2.0's
// exact bytes.
type fixture struct {
	Comment string            `json:"comment"`
	Version string            `json:"version"`
	Clock   string            `json:"clock"`
	Cases   map[string]string `json:"cases"`
	Records map[string]string `json:"records"`
	Bodies  map[string]string `json:"bodies"`
}

func main() {
	if err := run(os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "outboxv020:", err)
		os.Exit(1)
	}
}

func run(w io.Writer) error {
	dir, err := os.MkdirTemp("", "outboxv020")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	db, err := bbolt.Open(filepath.Join(dir, "messages.db"), 0o600, nil)
	if err != nil {
		return err
	}
	defer db.Close()

	// A clock with nanoseconds, in a zone that isn't UTC, so the upgrade
	// shows it keeps both the instant and the precision.
	eet := time.FixedZone("EET", 2*60*60)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 123456789, eet)
	now := t0
	clock := func() time.Time { return now }

	// What each transport answers next, and a hook that runs inside Deliver.
	var (
		answer   error
		inFlight func()
	)
	deliver := messages.TransportFunc(func(ctx context.Context, e messages.Envelope) error {
		if inFlight != nil {
			inFlight()
		}
		return answer
	})

	m, err := messages.New(db, config{}, nil,
		messages.WithClock(clock),
		messages.WithTransport(messages.Email, deliver),
		messages.WithTransport(messages.SMS, deliver),
		messages.WithTransport(messages.Push, deliver),
	)
	if err != nil {
		return err
	}

	email := messages.Declare(messages.Spec[string]{
		Key:      "fixture.email",
		Channels: messages.Email,
		Subject:  func(_ context.Context, s string) string { return "Subject " + s },
		Text:     func(_ context.Context, s string) string { return "Text " + s },
		HTML: func(_ context.Context, s string) messages.Renderer {
			return messages.RendererFunc(func(_ context.Context, w io.Writer) error {
				_, err := io.WriteString(w, "<p>HTML "+s+"</p>")
				return err
			})
		},
	})
	sms := messages.Declare(messages.Spec[string]{
		Key:      "fixture.sms",
		Channels: messages.SMS,
		Text:     func(_ context.Context, s string) string { return "SMS " + s },
	})
	pushData := messages.Declare(messages.Spec[map[string]string]{
		Key:      "fixture.push_data",
		Channels: messages.Push,
		Subject:  func(_ context.Context, _ map[string]string) string { return "Title" },
		Text:     func(_ context.Context, _ map[string]string) string { return "Body" },
		Data:     func(_ context.Context, d map[string]string) map[string]string { return d },
	})
	pushPlain := messages.Declare(messages.Spec[string]{
		Key:      "fixture.push_plain",
		Channels: messages.Push,
		Subject:  func(_ context.Context, s string) string { return "Title " + s },
		Text:     func(_ context.Context, s string) string { return "Body " + s },
	})

	ctx := context.Background()
	ana := messages.Recipient{Channel: messages.Email, Address: "ana@confab.example", Name: "Ana", Locale: "ar"}
	phone := messages.Recipient{Channel: messages.SMS, Address: "+201012345678", Locale: "en"}
	device := messages.Recipient{Channel: messages.Push, Address: `{"endpoint":"https://push.example/x","keys":{"p256dh":"k","auth":"a"}}`}
	cases := map[string]string{}
	snapshots := map[string][2][]byte{}

	send := func(name string, to messages.Recipient, msg messages.Message) error {
		id, err := m.Send(ctx, to, msg)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		cases[name] = string(id)
		return nil
	}

	// Terminal states first: each leaves a record without a body.
	answer = nil
	if err := send("sent", ana, email.With("sent")); err != nil {
		return err
	}
	if err := m.Flush(ctx); err != nil {
		return err
	}
	answer = messages.Permanent(errors.New("rejected"))
	if err := send("failed", phone, sms.With("failed")); err != nil {
		return err
	}
	if err := m.Flush(ctx); err != nil {
		return err
	}
	if err := send("cancelled", ana, email.With("cancelled")); err != nil {
		return err
	}
	if err := m.Cancel(ctx, messages.ID(cases["cancelled"])); err != nil {
		return err
	}
	if err := send("expired", device, pushPlain.With("expired").NotAfter(now.Add(time.Minute))); err != nil {
		return err
	}
	now = now.Add(2 * time.Minute)
	if err := m.Flush(ctx); err != nil {
		return err
	}

	// A temporary error: still queued, one attempt made, due again later.
	answer = errors.New("try again")
	if err := send("backed_off", phone, sms.With("backed_off")); err != nil {
		return err
	}
	if err := m.Flush(ctx); err != nil {
		return err
	}

	// In flight: the values as they are while Deliver runs, after the claim
	// committed, as a crash would leave them.
	if err := send("in_flight", ana, email.With("in_flight")); err != nil {
		return err
	}
	inFlight = func() {
		id := []byte(cases["in_flight"])
		_ = db.View(func(tx *bbolt.Tx) error {
			root := tx.Bucket([]byte("messages"))
			rec := append([]byte(nil), root.Bucket([]byte("records")).Get(id)...)
			body := append([]byte(nil), root.Bucket([]byte("bodies")).Get(id)...)
			snapshots["in_flight"] = [2][]byte{rec, body}
			return nil
		})
	}
	if err := m.Flush(ctx); err != nil {
		return err
	}
	inFlight = nil

	// Queued and never tried.
	if err := send("queued", ana, email.With("queued")); err != nil {
		return err
	}
	if err := send("scheduled", phone, sms.With("scheduled").NotBefore(now.Add(time.Hour)).NotAfter(now.Add(2*time.Hour))); err != nil {
		return err
	}
	farFuture := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	if err := send("push_data", device, pushData.With(map[string]string{"room": "Hall B", "talk_id": "42"}).NotAfter(farFuture)); err != nil {
		return err
	}
	if err := send("push_empty_data", device, pushData.With(map[string]string{})); err != nil {
		return err
	}
	if err := send("push_nil_data", device, pushPlain.With("nil")); err != nil {
		return err
	}

	f := fixture{
		Comment: "Raw outbox values written by messages v0.2.0 (testdata/outboxv020). Do not edit; regenerate.",
		Version: "v0.2.0",
		Clock:   now.Format(time.RFC3339Nano),
		Cases:   cases,
		Records: map[string]string{},
		Bodies:  map[string]string{},
	}
	err = db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte("messages"))
		if err := root.Bucket([]byte("records")).ForEach(func(k, v []byte) error {
			f.Records[string(k)] = string(v)
			return nil
		}); err != nil {
			return err
		}
		return root.Bucket([]byte("bodies")).ForEach(func(k, v []byte) error {
			f.Bodies[string(k)] = string(v)
			return nil
		})
	})
	if err != nil {
		return err
	}
	snap, ok := snapshots["in_flight"]
	if !ok || len(snap[0]) == 0 || len(snap[1]) == 0 {
		return errors.New("in_flight: Deliver ran without a claimed record and body")
	}
	f.Records[cases["in_flight"]] = string(snap[0])
	f.Bodies[cases["in_flight"]] = string(snap[1])

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(f)
}
