package inbox_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/epistemer/messages"
	"github.com/epistemer/messages/inbox"
)

// Faulty is a kind with a fault in every function it has, for the notices whose data names it.
// What its panics say holds the data, as an app's may.
var (
	FaultyMessage = messages.Declare(messages.Spec[string]{
		Key:      "test.faulty",
		Channels: messages.Email | messages.SMS,
		Subject:  func(_ context.Context, at string) string { return "subject" },
		Text:     func(_ context.Context, at string) string { return fault("message", at) },
	})
	Faulty = inbox.Declare(inbox.Spec[string]{
		Key:      "test.faulty",
		Title:    func(_ context.Context, at string) string { return fault("title", at) },
		Text:     func(_ context.Context, at string) string { return fault("text", at) },
		Link:     func(_ context.Context, at string) string { return fault("link", at) },
		Also:     func(at string) messages.Message { fault("also", at); return FaultyMessage.With(at) },
		Channels: messages.Email | messages.SMS,
	})
)

// fault panics when it stands where at says, and is the text of a good notice elsewhere.
func fault(here, at string) string {
	switch at {
	case here:
		panic("no such order: 4711 of Ada, in " + here)
	case here + " out of range":
		return []string{"one"}[len(at)]
	}
	return "good " + here
}

func quiet() inbox.Option { return inbox.WithLogger(slog.New(slog.DiscardHandler)) }

// A notice whose Also, or the message it makes, panics is an error of that notice: the others go
// out, its other channels too, and it is tried once more with each round, as any that fails.
func TestRelaySurvivesANoticeThatPanics(t *testing.T) {
	pool := db(t)
	var log bytes.Buffer
	box := inbox.New(inbox.WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	m, _, queue := sender(t)
	_ = m
	tried := 0
	send := func(ctx context.Context, to inbox.Receiver, ch messages.Channel, msg messages.Message) error {
		tried++
		return queue(ctx, to, ch, msg)
	}
	put(t, pool, box, ada, Faulty.With("also"))
	put(t, pool, box, ada, Faulty.With("message"))
	put(t, pool, box, ada, Faulty.With("also out of range"))
	good := put(t, pool, box, ada, Paid.With("P1"))

	const rounds = 5
	for round := range rounds {
		tried = 0
		n, err := box.Relay(t.Context(), pool, 0, send)
		want, tries := 0, 2 // the message's email and SMS
		if round == 0 {
			want, tries = 2, 4
		}
		if n != want || tried != tries {
			t.Errorf("round %d: relayed %d in %d tries, want %d in %d", round, n, tried, want, tries)
		}
		if err == nil {
			t.Fatal("Relay returned no error")
		}
		said := err.Error()
		if got := strings.Count(said, "test.faulty panicked"); got != 4 {
			t.Errorf("round %d: %d faults in the error, want 4:\n%s", round, got, said)
		}
		if strings.Contains(said, "4711") || strings.Contains(said, "goroutine") || !strings.Contains(said, "index out of range") {
			t.Errorf("round %d: the error holds the notice's words or a stack, or not the runtime's words:\n%s", round, said)
		}
	}
	// Each place where the kind panics is in the log once, with where that is.
	said := log.String()
	if got := strings.Count(said, "a notice panicked"); got != 2 {
		t.Errorf("%d lines for %d rounds, want one for Also and one for the message:\n%s", got, rounds, said)
	}
	for _, want := range []string{"kind=test.faulty", "panic_test.go"} {
		if !strings.Contains(said, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	if strings.Contains(said, "4711") || strings.Contains(said, "Ada") {
		t.Errorf("the log has the notice's words:\n%s", said)
	}
	// The good one is done, and a channel of a faulty one stays until it goes.
	var left int
	if err := pool.QueryRow(t.Context(), "select relay from inbox where id = $1", good).Scan(&left); err != nil || left != 0 {
		t.Errorf("the good notice still has channels %d, %v", left, err)
	}
	if err := pool.QueryRow(t.Context(), "select count(*) from inbox where relay <> 0").Scan(&left); err != nil || left != 3 {
		t.Errorf("%d notices wait, %v; want the three faulty ones", left, err)
	}
	n, err := box.Relay(t.Context(), pool, 2, func(context.Context, inbox.Receiver, messages.Channel, messages.Message) error { return nil })
	if n != 2 || err == nil {
		t.Errorf("once the message's text is mended: %d, %v; want its two channels", n, err)
	}
}

// One channel whose send panics doesn't keep the notice from the other.
func TestRelaySurvivesASendThatPanics(t *testing.T) {
	pool := db(t)
	box := inbox.New(quiet())
	put(t, pool, box, ada, Paid.With("P1"))
	put(t, pool, box, bob, Paid.With("P2"))
	n, err := box.Relay(t.Context(), pool, 0, func(_ context.Context, _ inbox.Receiver, ch messages.Channel, _ messages.Message) error {
		if ch == messages.Email {
			panic(errors.New("nobody at ada@shop.example"))
		}
		return nil
	})
	if n != 2 || err == nil || strings.Contains(err.Error(), "ada@shop.example") {
		t.Errorf("Relay = %d, %v; want both SMS and no address", n, err)
	}
	if n, err := box.Relay(t.Context(), pool, 0, func(_ context.Context, _ inbox.Receiver, ch messages.Channel, _ messages.Message) error {
		if ch != messages.Email {
			t.Errorf("%s again", ch)
		}
		return nil
	}); n != 2 || err != nil {
		t.Errorf("the next Relay = %d, %v; want both emails", n, err)
	}
}

// A notice whose title, text or link panics has Err, as one whose data no longer decodes: the
// reader still gets the rest of the page.
func TestListsSurviveANoticeThatPanics(t *testing.T) {
	pool := db(t)
	var log bytes.Buffer
	box := inbox.New(inbox.WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	put(t, pool, box, ada, Note.With("first"))
	for _, at := range []string{"title", "text", "link"} {
		put(t, pool, box, ada, Faulty.With(at))
	}
	put(t, pool, box, ada, Note.With("last"))
	for name, list := range lists(box) {
		page, err := list(t.Context(), pool, ada, 0, 0)
		if err != nil || len(page) != 5 || page[0].Title != "last" || page[4].Title != "first" {
			t.Fatalf("%s = %+v, %v", name, page, err)
		}
		for _, e := range page[1:4] {
			if e.Err == nil || e.Kind != Faulty.Key() || e.Title+e.Text+e.Link != "" || strings.Contains(e.Err.Error(), "4711") {
				t.Errorf("%s: %+v, want Err and no texts", name, e)
			}
		}
	}
	if got := strings.Count(log.String(), "a notice panicked"); got != 1 || strings.Contains(log.String(), "4711") {
		t.Errorf("%d lines in the log, want one without the notice's words:\n%s", got, log.String())
	}
}
