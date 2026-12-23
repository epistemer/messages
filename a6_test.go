package messages

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

// A6 (Confab F58): a send's WithSubject tag reaches the Record and every
// Event, on a persistent message and on a Secret one.
func TestWithSubjectTagReachesRecordAndEvents(t *testing.T) {
	db, _ := openTestDB(t)
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	smsTr := newFakeTransport()
	rec := &fakeRecorder{}
	m, err := New(db, defaultTestConfig(), nil, WithClock(clk.Now), WithTransport(SMS, smsTr), WithRecorder(rec))
	if err != nil {
		t.Fatal(err)
	}
	kind := Declare(Spec[string]{Key: "test.subject", Channels: SMS, Text: func(_ context.Context, s string) string { return s }})
	secret := Declare(Spec[string]{Key: "test.subject_secret", Channels: SMS, Secret: true, Text: func(_ context.Context, s string) string { return s }})
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	ctx := context.Background()

	sent, err := m.Send(ctx, to, kind.With("a").WithSubject("u-ada"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	cancelled, err := m.Send(ctx, to, kind.With("b").WithSubject("u-grace").NotBefore(t0.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	untagged, err := m.Send(ctx, to, kind.With("c"))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := m.Send(ctx, to, secret.With("123456").NotAfter(t0.Add(time.Hour)).WithSubject("u-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Cancel(ctx, cancelled); err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	for id, want := range map[ID]string{sent: "u-ada", cancelled: "u-grace", untagged: "", sec: "u-secret"} {
		r, err := m.Record(ctx, id)
		if err != nil {
			t.Fatalf("Record %s: %v", id, err)
		}
		if r.Subject != want {
			t.Errorf("Record %s Subject = %q, want %q", id, r.Subject, want)
		}
	}
	got := map[ID]string{}
	for _, ev := range rec.Events() {
		got[ev.ID] = ev.Subject
	}
	for id, want := range map[ID]string{sent: "u-ada", cancelled: "u-grace", untagged: "", sec: "u-secret"} {
		if g, ok := got[id]; !ok || g != want {
			t.Errorf("Event of %s Subject = %q (seen %v), want %q", id, g, ok, want)
		}
	}
}

func TestWithSubjectRefusesAnInvalidTag(t *testing.T) {
	db, _ := openTestDB(t)
	m, err := New(db, defaultTestConfig(), nil, WithTransport(SMS, newFakeTransport()))
	if err != nil {
		t.Fatal(err)
	}
	kind := Declare(Spec[string]{Key: "test.subject_bad", Channels: SMS, Text: func(_ context.Context, s string) string { return s }})
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	for name, tag := range map[string]string{
		"too long":           strings.Repeat("x", MaxSubject+1),
		"not utf-8":          "\xff\xfe",
		"a newline":          "u-ada\nBcc: x",
		"a tab":              "u\tada",
		"a null byte":        "u\x00",
		"a line separator":   "u-attacker\u2028INFO state=Sent",
		"a bidi override":    "u-\u202eadmin",
		"a zero-width space": "u-admin\u200b",
		"a no-break space":   "u\u00a0ada",
	} {
		if _, err := m.Send(context.Background(), to, kind.With("x").WithSubject(tag)); !errors.Is(err, ErrInvalidSubject) {
			t.Errorf("%s: Send err = %v, want ErrInvalidSubject", name, err)
		}
	}
	if _, err := m.Send(context.Background(), to, kind.With("x").WithSubject(strings.Repeat("\u00e9", MaxSubject/2))); err != nil {
		t.Errorf("a tag of exactly MaxSubject bytes: %v", err)
	}
}

// The subject and the first attempt's time survive the outbox's codec.
func TestA6FieldsRoundTrip(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	r := Record{ID: "id1", Kind: "k", Channel: SMS, State: Queued, Attempts: 1, Created: t0, Updated: t0, Subject: "u-ada"}
	raw, err := encodeRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	back, err := decodeRecord([]byte("id1"), raw)
	if err != nil || back.Subject != "u-ada" {
		t.Fatalf("record round trip: %+v, %v", back, err)
	}
	b := storedBody{
		Envelope:       Envelope{ID: "id1", To: Recipient{Channel: SMS, Address: "+20"}},
		FirstDueAt:     t0,
		NextDueAt:      t0,
		FirstAttemptAt: t0.Add(time.Minute),
	}
	raw, err = encodeBody(b)
	if err != nil {
		t.Fatal(err)
	}
	bb, err := decodeBody([]byte("id1"), raw)
	if err != nil || !bb.FirstAttemptAt.Equal(t0.Add(time.Minute)) {
		t.Fatalf("body round trip: %+v, %v", bb, err)
	}
	// A body written before A6 has no first attempt: the age counts from
	// the first due time, as it did.
	b.FirstAttemptAt = time.Time{}
	if !b.ageOrigin().Equal(t0) {
		t.Errorf("ageOrigin without a first attempt = %v, want the first due time %v", b.ageOrigin(), t0)
	}
}

// A6 (Confab F60): retry.max_age bounds retries, counted from the first
// attempt. A message nobody has tried is never failed by it, however long the
// loop was stopped.
func TestRetryAgeCountsFromTheFirstAttempt(t *testing.T) {
	db, _ := openTestDB(t)
	t0 := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	cfg := defaultTestConfig()
	cfg.retryMaxAge = 24 * time.Hour
	cfg.retryAttempts = 10
	smsTr := newFakeTransport()
	rec := &fakeRecorder{}
	m, err := New(db, cfg, nil, WithClock(clk.Now), WithTransport(SMS, smsTr), WithRecorder(rec))
	if err != nil {
		t.Fatal(err)
	}
	kind := Declare(Spec[string]{Key: "test.age", Channels: SMS, Text: func(_ context.Context, s string) string { return s }})
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	ctx := context.Background()

	// An outage longer than the age limit: the message falls due while the
	// loop doesn't run, and is delivered when it does.
	untried, err := m.Send(ctx, to, kind.With("untried"))
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(72 * time.Hour)
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.Record(ctx, untried); r.State != Sent || r.Attempts != 1 {
		t.Fatalf("a message due during an outage: %+v, want Sent after one attempt", r)
	}

	// A message that has been tried and kept failing is stopped once the age
	// limit, counted from its first attempt, has passed.
	smsTr.SetFunc(func(context.Context, Envelope) error { return errors.New("temporary") })
	tried, err := m.Send(ctx, to, kind.With("tried"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(ctx); err != nil { // attempt 1 at clk
		t.Fatal(err)
	}
	first := clk.Now()
	if r, _ := m.Record(ctx, tried); r.State != Queued || r.Attempts != 1 {
		t.Fatalf("after the first attempt: %+v", r)
	}
	clk.Advance(23 * time.Hour) // inside the age: it tries again
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.Record(ctx, tried); r.State != Queued || r.Attempts != 2 {
		t.Fatalf("inside the age limit: %+v, want Queued with 2 attempts", r)
	}
	clk.Advance(2 * time.Hour) // first + 25h: past the age
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	r, _ := m.Record(ctx, tried)
	if r.State != Failed {
		t.Fatalf("past the age limit: %+v, want Failed (first attempt %v, now %v)", r, first, clk.Now())
	}
	var limit bool
	for _, ev := range rec.Events() {
		if ev.ID == tried && ev.State == Failed && ev.Reason == ReasonRetryLimit {
			limit = true
		}
	}
	if !limit {
		t.Errorf("no retry_limit_exceeded event for %s: %+v", tried, rec.Events())
	}
}

func ageTestMessages(t *testing.T) (*Messages, *testClock, *fakeTransport, *fakeRecorder, *Kind[string], *Kind[string], func(ID) (Record, storedBody)) {
	t.Helper()
	db, _ := openTestDB(t)
	clk := newTestClock(time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC))
	cfg := defaultTestConfig()
	cfg.retryMaxAge = 24 * time.Hour
	cfg.retryAttempts = 10
	smsTr := newFakeTransport()
	smsTr.SetFunc(func(context.Context, Envelope) error { return errors.New("temporary") })
	rec := &fakeRecorder{}
	m, err := New(db, cfg, nil, WithClock(clk.Now), WithTransport(SMS, smsTr), WithRecorder(rec))
	if err != nil {
		t.Fatal(err)
	}
	kind := Declare(Spec[string]{Key: "test.age2", Channels: SMS, Text: func(_ context.Context, s string) string { return s }})
	secret := Declare(Spec[string]{Key: "test.age2_secret", Channels: SMS, Secret: true, Text: func(_ context.Context, s string) string { return s }})
	stored := func(id ID) (Record, storedBody) {
		var r Record
		var b storedBody
		err := db.View(func(tx *bbolt.Tx) error {
			root := tx.Bucket(m.topBucket)
			var err error
			if r, err = decodeRecord([]byte(id), root.Bucket(recordsBucket).Get([]byte(id))); err != nil {
				return err
			}
			if raw := root.Bucket(bodiesBucket).Get([]byte(id)); raw != nil {
				b, err = decodeBody([]byte(id), raw)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return r, b
	}
	return m, clk, smsTr, rec, kind, secret, stored
}

// The age counts from the first attempt, not from the first due time: a
// message first tried 30 hours after it was due still gets its full age of
// retries, and the next retry past that age stops it. Tested for a stored
// message and for a Secret one, which lives in memory.
func TestRetryAgeOriginIsTheFirstAttemptNotTheDueTime(t *testing.T) {
	m, clk, _, rec, kind, secret, stored := ageTestMessages(t)
	ctx := context.Background()
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	t0 := clk.Now()

	plain, err := m.Send(ctx, to, kind.With("p").WithSubject("u-plain"))
	if err != nil {
		t.Fatal(err)
	}
	sec, err := m.Send(ctx, to, secret.With("123456").NotAfter(t0.Add(200*time.Hour)).WithSubject("u-sec"))
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(30 * time.Hour) // the loop was stopped; both fell due 30 h ago
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	r, b := stored(plain)
	if r.State != Queued || r.Attempts != 1 || !b.FirstAttemptAt.Equal(t0.Add(30*time.Hour)) || !b.FirstDueAt.Equal(t0) {
		t.Fatalf("after the first attempt: %+v, body %+v", r, b)
	}
	clk.Advance(23 * time.Hour) // 53 h after due, 23 h after the first attempt
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []ID{plain, sec} {
		if r, _ := m.Record(ctx, id); r.State != Queued || r.Attempts != 2 {
			t.Fatalf("%s inside the age from its first attempt: %+v, want Queued with 2 attempts", id, r)
		}
	}
	clk.Advance(2 * time.Hour) // 25 h after the first attempt
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []ID{plain, sec} {
		if r, _ := m.Record(ctx, id); r.State != Failed {
			t.Fatalf("%s past the age from its first attempt: %+v, want Failed", id, r)
		}
	}
	tagged := map[ID]string{}
	for _, ev := range rec.Events() {
		if ev.State == Failed && ev.Reason == ReasonRetryLimit {
			tagged[ev.ID] = ev.Subject
		}
	}
	if tagged[plain] != "u-plain" || tagged[sec] != "u-sec" {
		t.Errorf("retry-limit events carry the tag: %v", tagged)
	}
}

// A retry the first attempt's RetryAfter would push past the age ends the
// message when that attempt finishes, as before A6.
func TestRetryAfterBeyondTheAgeFailsAtTheFirstAttempt(t *testing.T) {
	m, clk, smsTr, _, kind, _, _ := ageTestMessages(t)
	ctx := context.Background()
	smsTr.SetFunc(func(context.Context, Envelope) error { return RetryAfter(48*time.Hour, errors.New("throttled")) })
	id, err := m.Send(ctx, Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("x"))
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Hour)
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.Record(ctx, id); r.State != Failed || r.Attempts != 1 {
		t.Fatalf("RetryAfter past the age: %+v, want Failed after one attempt", r)
	}
}

// A body written before A6 has attempts and no first-attempt time: its age
// keeps counting from its first due time, as it did.
func TestPreA6BodyKeepsCountingFromTheDueTime(t *testing.T) {
	m, clk, _, _, kind, _, stored := ageTestMessages(t)
	ctx := context.Background()
	id, err := m.Send(ctx, Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("old"))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(ctx); err != nil { // attempt 1 at t0
		t.Fatal(err)
	}
	r, b := stored(id)
	b.FirstAttemptAt = time.Time{} // what v0.3.0 wrote
	if err := m.db.Update(func(tx *bbolt.Tx) error {
		return putBody(tx.Bucket(m.topBucket).Bucket(bodiesBucket), b)
	}); err != nil {
		t.Fatal(err)
	}
	if r.Attempts != 1 {
		t.Fatalf("setup: %+v", r)
	}
	clk.Advance(25 * time.Hour)
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if r, _ := m.Record(ctx, id); r.State != Failed {
		t.Fatalf("a pre-A6 body past 24 h from its due time: %+v, want Failed", r)
	}
}

// Every terminal Event of a tagged message carries the tag, on each path
// that makes one.
func TestSubjectOnEveryTerminalEvent(t *testing.T) {
	m, clk, smsTr, rec, kind, secret, _ := ageTestMessages(t)
	ctx := context.Background()
	smsTr.SetFunc(func(context.Context, Envelope) error { return nil })
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	t0 := clk.Now()

	secCancel, _ := m.Send(ctx, to, secret.With("1").NotAfter(t0.Add(10*time.Hour)).NotBefore(t0.Add(time.Hour)).WithSubject("u-sec-cancel"))
	plainExpire, _ := m.Send(ctx, to, kind.With("e").NotBefore(t0.Add(time.Hour)).NotAfter(t0.Add(2*time.Hour)).WithSubject("u-plain-expire"))
	secExpire, _ := m.Send(ctx, to, secret.With("2").NotBefore(t0.Add(time.Hour)).NotAfter(t0.Add(2*time.Hour)).WithSubject("u-sec-expire"))
	secLost, _ := m.Send(ctx, to, secret.With("3").NotBefore(t0.Add(500*time.Hour)).NotAfter(t0.Add(600*time.Hour)).WithSubject("u-sec-lost"))
	if err := m.Cancel(ctx, secCancel); err != nil {
		t.Fatal(err)
	}
	clk.Advance(3 * time.Hour)
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[ID]string{}
	states := map[ID]State{}
	for _, ev := range rec.Events() {
		got[ev.ID] = ev.Subject
		states[ev.ID] = ev.State
	}
	for id, want := range map[ID]string{secCancel: "u-sec-cancel", plainExpire: "u-plain-expire", secExpire: "u-sec-expire"} {
		if got[id] != want {
			t.Errorf("Event of %s (%s) Subject = %q, want %q", id, states[id], got[id], want)
		}
	}
	_ = secLost // Lost is emitted when Run stops; covered by the Run lifecycle test's Event, which has no tag.
}

// A stored record or body whose new fields can't be right is corrupt, not
// trusted: a subject that fails the tag rules, an unrepresentable time.
func TestDecodeRefusesAnInvalidSubjectAndFirstAttempt(t *testing.T) {
	raw, err := encodeRecord(Record{ID: "id1", Kind: "k", Channel: SMS, State: Queued, Subject: "u\nada"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeRecord([]byte("id1"), raw); err == nil {
		t.Error("decodeRecord accepted a subject with a newline")
	}
	b := storedBody{Envelope: Envelope{ID: "id1", To: Recipient{Channel: SMS, Address: "+20"}}, FirstAttemptAt: time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)}
	raw, err = encodeBody(b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeBody([]byte("id1"), raw); err == nil {
		t.Error("decodeBody accepted a first_attempt_at in the year 10000")
	}
}
