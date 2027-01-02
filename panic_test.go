package messages

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// A transport that panics costs its own message one attempt and nothing else: the others go out,
// it is tried again and given up as any other that fails, and the log has the fault without what
// it said, which may be the message.
func TestATransportThatPanics(t *testing.T) {
	db, _ := openTestDB(t)
	clk := newTestClock(time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC))
	var log bytes.Buffer
	tr, rec := newFakeTransport(), &fakeRecorder{}
	m, err := New(db, defaultTestConfig(), nil, WithClock(clk.Now), WithTransport(SMS, tr), WithRecorder(rec),
		WithLogger(slog.New(slog.NewTextHandler(&log, nil))))
	if err != nil {
		t.Fatal(err)
	}
	text := func(_ context.Context, s string) string { return s }
	plain := Declare(Spec[string]{Key: "test.panics", Channels: SMS, Text: text})
	secret := Declare(Spec[string]{Key: "test.panics_secret", Channels: SMS, Secret: true, Text: text})
	var none []string
	tr.SetFunc(func(_ context.Context, e Envelope) error {
		switch e.Text {
		case "always":
			panic("can't send " + e.Text + " to " + e.To.Address)
		case "once":
			if e.Attempt == 1 {
				_ = none[len(e.Text)]
			}
		}
		return nil
	})
	ctx := t.Context()
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	wants := map[ID]State{}
	for _, k := range []*Kind[string]{plain, secret} {
		for text, want := range map[string]State{"always": Failed, "once": Sent, "fine": Sent} {
			id, err := m.Send(ctx, to, k.With(text).NotAfter(clk.Now().Add(time.Hour)))
			if err != nil {
				t.Fatal(err)
			}
			wants[id] = want
		}
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(tr.Sent()); n != 2 {
		t.Errorf("%d messages went out beside the faults, want 2", n)
	}
	for range 3 {
		clk.Advance(time.Minute)
		if err := m.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range wants {
		r, err := m.Record(ctx, id)
		if err != nil || r.State != want || want == Failed && (r.Reason != ReasonRetryLimit || r.Attempts != 3) {
			t.Errorf("Record = %+v, %v; want %s", r, err, want)
		}
	}
	if n := len(rec.Events()); n != len(wants) {
		t.Errorf("%d events, want one for each message", n)
	}
	said := log.String()
	for _, want := range []string{"kind=test.panics ", "kind=test.panics_secret ", "panic=string", "index out of range", "panic_test.go"} {
		if !strings.Contains(said, want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	if strings.Contains(said, "always") || strings.Contains(said, to.Address) {
		t.Errorf("the log has what the panic said:\n%s", said)
	}
}

// The same while Run has the loops, where nothing above them would recover it.
func TestRunOutlivesATransportThatPanics(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newFakeTransport()
	m, err := New(db, defaultTestConfig(), nil, WithTransport(SMS, tr), WithLogger(slog.New(slog.DiscardHandler)),
		WithRecorder(RecorderFunc(func(context.Context, Event) { panic("so does the recorder") })))
	if err != nil {
		t.Fatal(err)
	}
	kind := Declare(Spec[string]{Key: "test.run_panics", Channels: SMS, Text: func(_ context.Context, s string) string { return s }})
	gone := make(chan struct{}, 1)
	tr.SetFunc(func(_ context.Context, e Envelope) error {
		if e.Text == "fault" {
			panic("fault")
		}
		gone <- struct{}{}
		return nil
	})
	ctx, stop := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- m.Run(ctx) }()
	for _, text := range []string{"fault", "fine", "fault", "fine"} {
		if _, err := m.Send(ctx, Recipient{Channel: SMS, Address: "+201012345678"}, kind.With(text)); err != nil {
			t.Fatal(err)
		}
		if text == "fine" {
			select {
			case <-gone:
			case <-time.After(5 * time.Second):
				t.Fatal("the loop has stopped")
			}
		}
	}
	stop()
	if err := <-ran; err != nil {
		t.Error(err)
	}
}

// A recorder that panics is in the log: it was recovered without a word.
func TestARecorderThatPanicsIsLogged(t *testing.T) {
	db, _ := openTestDB(t)
	var log bytes.Buffer
	m, err := New(db, defaultTestConfig(), nil, WithTransport(SMS, newFakeTransport()), WithLogger(slog.New(slog.NewTextHandler(&log, nil))),
		WithRecorder(RecorderFunc(func(context.Context, Event) { panic("row of u-ada") })))
	if err != nil {
		t.Fatal(err)
	}
	kind := Declare(Spec[string]{Key: "test.recorder_panics", Channels: SMS, Text: func(_ context.Context, s string) string { return s }})
	id, err := m.Send(t.Context(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if said := log.String(); !strings.Contains(said, "recorder panicked") || !strings.Contains(said, string(id)) ||
		!strings.Contains(said, "panic_test.go") || strings.Contains(said, "u-ada") {
		t.Errorf("the log:\n%s", said)
	}
}
