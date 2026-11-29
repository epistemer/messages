package messages

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/epistemer/errors"
	"go.etcd.io/bbolt"
)

func hasStoredBody(t *testing.T, db *bbolt.DB, bucket string, id ID) bool {
	t.Helper()
	var found bool
	err := db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(bucket))
		if root == nil {
			return nil
		}
		bb := root.Bucket(bodiesBucket)
		if bb == nil {
			return nil
		}
		found = bb.Get([]byte(id)) != nil
		return nil
	})
	if err != nil {
		t.Fatalf("db.View: %v", err)
	}
	return found
}

// TestAtLeastOnceSimulatedCrash verifies that if a process crashes mid-delivery
// after claiming a message (with ClaimedUntil lease and incremented Attempts persisted
// to bbolt before Deliver), reopening the bbolt file observes Attempts=1 and redelivers
// the message with Attempt=2 once the claim lease expires.
func TestAtLeastOnceSimulatedCrash(t *testing.T) {
	db, dbPath := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	cfg := defaultTestConfig()
	cfg.attemptTimeout = 10 * time.Second

	kind := Declare(Spec[string]{
		Key:      "test.crash_at_least_once",
		Channels: Email,
		Subject:  func(_ context.Context, _ string) string { return "Crash Test" },
		Text:     func(_ context.Context, s string) string { return s },
	})

	crashDBPath := filepath.Join(t.TempDir(), "crashed-outbox.db")
	var firstAttemptMessageID string

	// On Attempt 1 inside Deliver, the pre-Deliver bbolt transaction has already
	// committed Attempts=1 and ClaimedUntil=t0+10s to disk. Copy the live database
	// file at that exact moment to simulate an abrupt process crash mid-Deliver.
	crashingTr := TransportFunc(func(_ context.Context, e Envelope) error {
		firstAttemptMessageID = e.MessageID
		if err := db.Sync(); err != nil {
			t.Errorf("db.Sync: %v", err)
		}
		raw, err := os.ReadFile(dbPath)
		if err != nil {
			t.Errorf("ReadFile: %v", err)
			return err
		}
		if err := os.WriteFile(crashDBPath, raw, 0o600); err != nil {
			t.Errorf("WriteFile: %v", err)
			return err
		}
		return nil
	})

	m1, err := New(db, cfg, tr,
		WithClock(clk.Now),
		WithTransport(Email, crashingTr),
	)
	if err != nil {
		t.Fatalf("New m1: %v", err)
	}

	id, err := m1.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "speaker@confab.example",
	}, kind.With("Important talk acceptance"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := m1.Flush(context.Background()); err != nil {
		t.Fatalf("m1.Flush: %v", err)
	}

	// Open the mid-delivery snapshot in a second Messages instance (simulating process restart).
	crashDB, err := bbolt.Open(crashDBPath, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open crashDB: %v", err)
	}
	defer crashDB.Close()

	restartTr := newFakeTransport()
	rec := &fakeRecorder{}
	m2, err := New(crashDB, cfg, tr,
		WithClock(clk.Now),
		WithTransport(Email, restartTr),
		WithRecorder(rec),
	)
	if err != nil {
		t.Fatalf("New m2: %v", err)
	}

	// Immediately after reopen (at t0), Record must show State=Queued, Attempts=1,
	// and the body must still be in the bodies bucket with an active claim lease.
	rBefore, err := m2.Record(context.Background(), id)
	if err != nil {
		t.Fatalf("m2.Record before lease expiry: %v", err)
	}
	if rBefore.State != Queued || rBefore.Attempts != 1 {
		t.Fatalf("after simulated crash: Record = %+v, want State=Queued Attempts=1", rBefore)
	}
	if !hasStoredBody(t, crashDB, defaultBucketName, id) {
		t.Fatalf("expected body to remain in bbolt bodies bucket after mid-delivery crash")
	}

	// Flushing before the 10s claim lease expires must not redeliver yet.
	clk.Advance(5 * time.Second)
	if err := m2.Flush(context.Background()); err != nil {
		t.Fatalf("m2.Flush before lease expiry: %v", err)
	}
	if got := len(restartTr.Sent()); got != 0 {
		t.Fatalf("expected 0 deliveries before lease expiry, got %d", got)
	}

	// Advance clock past the 10s claim lease and flush -> redelivered with Attempt=2.
	clk.Advance(6 * time.Second)
	if err := m2.Flush(context.Background()); err != nil {
		t.Fatalf("m2.Flush after lease expiry: %v", err)
	}

	sent := restartTr.Sent()
	if len(sent) != 1 {
		t.Fatalf("expected 1 redelivery after lease expiry, got %d", len(sent))
	}
	if sent[0].ID != id || sent[0].MessageID != firstAttemptMessageID || sent[0].Attempt != 2 {
		t.Fatalf("redelivered envelope = %+v, want ID=%s MessageID=%s Attempt=2", sent[0], id, firstAttemptMessageID)
	}

	rAfter, err := m2.Record(context.Background(), id)
	if err != nil {
		t.Fatalf("m2.Record after redelivery: %v", err)
	}
	if rAfter.State != Sent || rAfter.Attempts != 2 {
		t.Fatalf("after redelivery: Record = %+v, want State=Sent Attempts=2", rAfter)
	}
	if hasStoredBody(t, crashDB, defaultBucketName, id) {
		t.Fatalf("expected body deleted from bbolt bodies bucket after Sent")
	}
}

func TestBackoffRetryAfterAndRetryLimits(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	cfg := defaultTestConfig()
	cfg.retryAttempts = 3
	cfg.retryMaxAge = 10 * time.Minute

	smsTr := newFakeTransport()
	rec := &fakeRecorder{}
	m, err := New(db, cfg, tr,
		WithClock(clk.Now),
		WithTransport(SMS, smsTr),
		WithRecorder(rec),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	kind := Declare(Spec[string]{
		Key:      "test.backoff",
		Channels: SMS,
		Text:     func(_ context.Context, s string) string { return s },
	})

	// Case 1: Temporary error on attempt 1 (backoff in [500ms, 1s]),
	// RetryAfter(30s) on attempt 2, success on attempt 3.
	var attempts []int
	smsTr.SetFunc(func(_ context.Context, e Envelope) error {
		attempts = append(attempts, e.Attempt)
		switch e.Attempt {
		case 1:
			return errors.New("temporary gateway timeout")
		case 2:
			return RetryAfter(30*time.Second, errors.New("HTTP 429 too many requests"))
		default:
			return nil
		}
	})

	id1, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("hello"))
	if err != nil {
		t.Fatalf("Send id1: %v", err)
	}

	// Attempt 1 runs and fails temporarily.
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush 1: %v", err)
	}
	r1, _ := m.Record(context.Background(), id1)
	if r1.State != Queued || r1.Attempts != 1 {
		t.Fatalf("after attempt 1: Record = %+v, want State=Queued Attempts=1", r1)
	}

	// Immediate flush without advancing clock must not retry (jittered backoff >= 500ms).
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush immediate: %v", err)
	}
	if len(attempts) != 1 {
		t.Fatalf("expected still 1 attempt before backoff, got %v", attempts)
	}

	// Advance clock by 2s -> Attempt 2 runs and returns RetryAfter(30s).
	clk.Advance(2 * time.Second)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush 2: %v", err)
	}
	r1, _ = m.Record(context.Background(), id1)
	if r1.State != Queued || r1.Attempts != 2 {
		t.Fatalf("after attempt 2: Record = %+v, want State=Queued Attempts=2", r1)
	}

	// Advancing by 15s (< 30s RetryAfter) must not trigger attempt 3 yet.
	clk.Advance(15 * time.Second)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush before RetryAfter: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("expected RetryAfter(30s) to hold attempt 3 at +15s, got attempts=%v", attempts)
	}

	// Advance another 16s (total 31s >= 30s) -> Attempt 3 runs and succeeds.
	clk.Advance(16 * time.Second)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush 3: %v", err)
	}
	r1, _ = m.Record(context.Background(), id1)
	if r1.State != Sent || r1.Attempts != 3 {
		t.Fatalf("after attempt 3: Record = %+v, want State=Sent Attempts=3", r1)
	}

	// Case 2: Exhausting retry.attempts (3 attempts all fail temporarily) -> State=Failed, Reason=ReasonRetryLimit.
	smsTr.SetFunc(func(_ context.Context, _ Envelope) error {
		return errors.New("persistent network outage")
	})
	id2, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("fail-attempts"))
	if err != nil {
		t.Fatalf("Send id2: %v", err)
	}
	for i := 1; i <= 3; i++ {
		if err := m.Flush(context.Background()); err != nil {
			t.Fatalf("id2 Flush %d: %v", i, err)
		}
		clk.Advance(10 * time.Second)
	}
	r2, err := m.Record(context.Background(), id2)
	if err != nil {
		t.Fatalf("Record id2: %v", err)
	}
	if r2.State != Failed || r2.Attempts != 3 {
		t.Fatalf("after exhausting attempts: Record = %+v, want State=Failed Attempts=3", r2)
	}
	if hasStoredBody(t, db, defaultBucketName, id2) {
		t.Fatalf("expected body deleted after retry limit failure")
	}

	// Case 3: Exhausting retry.max_age (RetryAfter pushes next attempt past FirstDueAt + MaxAge).
	smsTr.SetFunc(func(_ context.Context, _ Envelope) error {
		return RetryAfter(15*time.Minute, errors.New("long throttle"))
	})
	id3, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("fail-max-age"))
	if err != nil {
		t.Fatalf("Send id3: %v", err)
	}
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("id3 Flush: %v", err)
	}
	r3, _ := m.Record(context.Background(), id3)
	if r3.State != Failed || r3.Attempts != 1 {
		t.Fatalf("after exceeding retry.max_age: Record = %+v, want State=Failed Attempts=1", r3)
	}

	var limitEvents int
	for _, ev := range rec.Events() {
		if (ev.ID == id2 || ev.ID == id3) && ev.State == Failed {
			limitEvents++
			if ev.Reason != ReasonRetryLimit || ev.Address != "" {
				t.Fatalf("retry limit event = %+v, want Reason=%q Address=\"\"", ev, ReasonRetryLimit)
			}
		}
	}
	if limitEvents != 2 {
		t.Fatalf("expected 2 retry limit Recorder events, got %d (%+v)", limitEvents, rec.Events())
	}
}

func TestPermanentUndeliverableAndRecorderPrivacy(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	emailTr := newFakeTransport()
	pushTr := newFakeTransport()
	rec := &fakeRecorder{}

	m, err := New(db, defaultTestConfig(), tr,
		WithClock(clk.Now),
		WithLogger(logger),
		WithRecorder(rec),
		WithTransport(Email, emailTr),
		WithTransport(Push, pushTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const (
		rawTransportSecret = "RAW_SMTP_PASSWORD_OR_PROVIDER_ERROR_99182"
		subjectMarker      = "PRIVATE_SUBJECT_MARKER_88172"
		bodyMarker         = "PRIVATE_BODY_MARKER_77261"
		pushToken          = "PUSH_SUBSCRIPTION_SECRET_TOKEN_66554"
	)

	kind := Declare(Spec[string]{
		Key:      "test.classification",
		Channels: Email | Push,
		Subject:  func(_ context.Context, _ string) string { return subjectMarker },
		Text:     func(_ context.Context, _ string) string { return bodyMarker },
	})

	// 1. Permanent failure stops on Attempt 1, emits ReasonPermanent and empty Event.Address.
	emailTr.SetFunc(func(_ context.Context, _ Envelope) error {
		return Permanent(errors.New("535 bad credentials " + rawTransportSecret))
	})
	permID, err := m.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "valid-user@confab.example",
	}, kind.With("perm"))
	if err != nil {
		t.Fatalf("Send permID: %v", err)
	}

	// 2. Undeliverable failure stops on Attempt 1, emits ReasonUndeliverable and populates Event.Address.
	pushTr.SetFunc(func(_ context.Context, _ Envelope) error {
		return Undeliverable(errors.New("410 Gone " + rawTransportSecret))
	})
	undelivID, err := m.Send(context.Background(), Recipient{
		Channel: Push,
		Address: pushToken,
	}, kind.With("undeliv"))
	if err != nil {
		t.Fatalf("Send undelivID: %v", err)
	}

	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	rPerm, _ := m.Record(context.Background(), permID)
	if rPerm.State != Failed || rPerm.Attempts != 1 {
		t.Fatalf("Permanent Record = %+v, want State=Failed Attempts=1", rPerm)
	}
	if hasStoredBody(t, db, defaultBucketName, permID) {
		t.Fatalf("expected body deleted on Permanent failure")
	}

	rUndeliv, _ := m.Record(context.Background(), undelivID)
	if rUndeliv.State != Failed || rUndeliv.Attempts != 1 {
		t.Fatalf("Undeliverable Record = %+v, want State=Failed Attempts=1", rUndeliv)
	}
	if hasStoredBody(t, db, defaultBucketName, undelivID) {
		t.Fatalf("expected body deleted on Undeliverable failure")
	}

	events := rec.Events()
	if len(events) != 2 {
		t.Fatalf("expected 2 Recorder events, got %d: %+v", len(events), events)
	}
	for _, ev := range events {
		switch ev.ID {
		case permID:
			if ev.State != Failed || ev.Reason != ReasonPermanent || ev.Address != "" {
				t.Fatalf("Permanent event = %+v, want State=Failed Reason=%q Address=\"\"", ev, ReasonPermanent)
			}
		case undelivID:
			if ev.State != Failed || ev.Reason != ReasonUndeliverable || ev.Address != pushToken {
				t.Fatalf("Undeliverable event = %+v, want State=Failed Reason=%q Address=%q", ev, ReasonUndeliverable, pushToken)
			}
		default:
			t.Fatalf("unexpected event ID %q", ev.ID)
		}
		if strings.Contains(ev.Reason, rawTransportSecret) {
			t.Fatalf("Event.Reason leaked raw transport error: %q", ev.Reason)
		}
	}

	// Verify operational logs contain masked addresses and never contain subject, body, push token, or raw transport error.
	logs := logBuf.String()
	if !strings.Contains(logs, "v***@confab.example") {
		t.Fatalf("expected masked email address v***@confab.example in logs:\n%s", logs)
	}
	for _, forbidden := range []string{
		rawTransportSecret,
		subjectMarker,
		bodyMarker,
		pushToken,
		"valid-user@confab.example",
	} {
		if strings.Contains(logs, forbidden) {
			t.Fatalf("slog output leaked %q:\n%s", forbidden, logs)
		}
	}
}

func TestExpiryAndCancel(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)

	smsTr := newFakeTransport()
	rec := &fakeRecorder{}
	m, err := New(db, defaultTestConfig(), tr,
		WithClock(clk.Now),
		WithRecorder(rec),
		WithTransport(SMS, smsTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ordKind := Declare(Spec[string]{
		Key:      "test.ordinary_sms",
		Channels: SMS,
		Text:     func(_ context.Context, s string) string { return s },
	})
	secKind := Declare(Spec[string]{
		Key:      "test.secret_sms",
		Channels: SMS,
		Secret:   true,
		Text:     func(_ context.Context, s string) string { return s },
	})

	// 1. Ordinary and Secret messages that reach NotAfter before delivery become Expired with 0 attempts.
	expOrdID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"},
		ordKind.With("expire ordinary").NotBefore(t0.Add(10*time.Second)).NotAfter(t0.Add(20*time.Second)))
	if err != nil {
		t.Fatalf("Send expOrdID: %v", err)
	}
	expSecID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"},
		secKind.With("expire secret").NotBefore(t0.Add(10*time.Second)).NotAfter(t0.Add(20*time.Second)))
	if err != nil {
		t.Fatalf("Send expSecID: %v", err)
	}

	clk.Advance(25 * time.Second)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush expired: %v", err)
	}
	if len(smsTr.Sent()) != 0 {
		t.Fatalf("expired messages must not be delivered, got %d deliveries", len(smsTr.Sent()))
	}
	for _, id := range []ID{expOrdID, expSecID} {
		r, err := m.Record(context.Background(), id)
		if err != nil {
			t.Fatalf("Record(%s): %v", id, err)
		}
		if r.State != Expired || r.Attempts != 0 {
			t.Fatalf("Record(%s) = %+v, want State=Expired Attempts=0", id, r)
		}
	}
	if hasStoredBody(t, db, defaultBucketName, expOrdID) {
		t.Fatalf("expected expired ordinary message body deleted from bbolt")
	}

	// 2. Cancel queued ordinary and secret messages; verify ErrNotFound and ErrNotQueued.
	now := clk.Now()
	canOrdID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"},
		ordKind.With("cancel ordinary").NotBefore(now.Add(time.Hour)))
	if err != nil {
		t.Fatalf("Send canOrdID: %v", err)
	}
	canSecID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"},
		secKind.With("cancel secret").NotBefore(now.Add(time.Hour)).NotAfter(now.Add(2*time.Hour)))
	if err != nil {
		t.Fatalf("Send canSecID: %v", err)
	}

	if err := m.Cancel(context.Background(), "00000000000000000000000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Cancel unknown ID = %v, want ErrNotFound", err)
	}
	if err := m.Cancel(context.Background(), ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Cancel empty ID = %v, want ErrNotFound", err)
	}

	for _, id := range []ID{canOrdID, canSecID} {
		if err := m.Cancel(context.Background(), id); err != nil {
			t.Fatalf("Cancel(%s): %v", id, err)
		}
		r, err := m.Record(context.Background(), id)
		if err != nil || r.State != Cancelled {
			t.Fatalf("Record(%s) after Cancel = %+v, err=%v", id, r, err)
		}
		// Second Cancel on already-Cancelled message must return ErrNotQueued.
		if err := m.Cancel(context.Background(), id); !errors.Is(err, ErrNotQueued) {
			t.Fatalf("second Cancel(%s) = %v, want ErrNotQueued", id, err)
		}
	}
	if hasStoredBody(t, db, defaultBucketName, canOrdID) {
		t.Fatalf("expected cancelled ordinary message body deleted from bbolt")
	}

	// Cancel on an in-flight message must return ErrNotQueued.
	var inFlightID ID
	smsTr.SetFunc(func(ctx context.Context, _ Envelope) error {
		if err := m.Cancel(ctx, inFlightID); !errors.Is(err, ErrNotQueued) {
			t.Errorf("Cancel while in flight = %v, want ErrNotQueued", err)
		}
		return nil
	})
	inFlightID, err = m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, ordKind.With("in-flight"))
	if err != nil {
		t.Fatalf("Send inFlightID: %v", err)
	}
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush inFlightID: %v", err)
	}
}

func TestSecretsAbsentFromRawBboltBytesAndCompact(t *testing.T) {
	db, dbPath := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)

	emailTr := newFakeTransport()
	smsTr := newFakeTransport()
	m, err := New(db, defaultTestConfig(), tr,
		WithClock(clk.Now),
		WithTransport(Email, emailTr),
		WithTransport(SMS, smsTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const (
		secretBodyMarker = "SECRET_OTP_MARKER_9948271_NEVER_TOUCH_DISK"
		secretPhone      = "+201099887766"
		ordinaryMarker   = "ORDINARY_TALK_MARKER_7736152_ON_DISK_UNTIL_COMPACT"
	)

	secretKind := Declare(Spec[string]{
		Key:      "auth.sign_in_code",
		Channels: SMS,
		Secret:   true,
		Text:     func(_ context.Context, code string) string { return "Code: " + code + " " + strings.Repeat("s-", 256) },
	})
	ordinaryKind := Declare(Spec[string]{
		Key:      "confab.talk_accepted",
		Channels: Email,
		Subject:  func(_ context.Context, _ string) string { return "Talk Accepted" },
		Text:     func(_ context.Context, s string) string { return "Body: " + s + " " + strings.Repeat("o-", 256) },
	})

	secretID, err := m.Send(context.Background(), Recipient{
		Channel: SMS,
		Address: secretPhone,
	}, secretKind.With(secretBodyMarker).NotAfter(t0.Add(5*time.Minute)))
	if err != nil {
		t.Fatalf("Send secret: %v", err)
	}

	ordinaryID, err := m.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "speaker@confab.example",
	}, ordinaryKind.With(ordinaryMarker))
	if err != nil {
		t.Fatalf("Send ordinary: %v", err)
	}

	// Inspect raw bbolt file bytes BEFORE delivery.
	if err := db.Sync(); err != nil {
		t.Fatalf("db.Sync: %v", err)
	}
	rawBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile before Flush: %v", err)
	}
	for _, secretBytes := range [][]byte{
		[]byte(secretBodyMarker),
		[]byte(secretPhone),
		[]byte(secretID),
	} {
		if bytes.Contains(rawBefore, secretBytes) {
			t.Fatalf("raw bbolt file before Flush contains secret data %q!", secretBytes)
		}
	}
	if !bytes.Contains(rawBefore, []byte(ordinaryMarker)) {
		t.Fatalf("expected raw bbolt file before Flush to contain ordinary body marker")
	}

	// Flush delivers both and deletes the ordinary body from the bodies bucket.
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Both records are available via Record() in State == Sent during the run.
	for _, id := range []ID{secretID, ordinaryID} {
		r, err := m.Record(context.Background(), id)
		if err != nil || r.State != Sent || r.Attempts != 1 {
			t.Fatalf("Record(%s) = %+v, err=%v", id, r, err)
		}
	}

	// Inspect raw bbolt file bytes AFTER delivery.
	if err := db.Sync(); err != nil {
		t.Fatalf("db.Sync after Flush: %v", err)
	}
	rawAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile after Flush: %v", err)
	}
	for _, secretBytes := range [][]byte{
		[]byte(secretBodyMarker),
		[]byte(secretPhone),
		[]byte(secretID),
	} {
		if bytes.Contains(rawAfter, secretBytes) {
			t.Fatalf("raw bbolt file after Flush contains secret data %q!", secretBytes)
		}
	}

	// Compact into a destination bbolt file and verify the deleted ordinary body marker is gone
	// while the ordinary Record ID remains.
	compactPath := filepath.Join(t.TempDir(), "compacted.db")
	compactDB, err := bbolt.Open(compactPath, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open compactDB: %v", err)
	}
	if err := m.Compact(compactDB); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := compactDB.Close(); err != nil {
		t.Fatalf("compactDB.Close: %v", err)
	}

	rawCompacted, err := os.ReadFile(compactPath)
	if err != nil {
		t.Fatalf("ReadFile compacted: %v", err)
	}
	if bytes.Contains(rawCompacted, []byte(ordinaryMarker)) {
		t.Fatalf("expected compacted bbolt file not to contain deleted ordinary body marker")
	}
	if !bytes.Contains(rawCompacted, []byte(ordinaryID)) {
		t.Fatalf("expected compacted bbolt file to retain ordinary Record ID")
	}
}

func TestRunLifecycleInFlightGraceAndSecretLost(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	cfg := defaultTestConfig()
	cfg.attemptTimeout = 200 * time.Millisecond

	inFlightEntered := make(chan struct{})
	releaseInFlight := make(chan struct{})
	smsDelivered := make(chan ID, 1)

	emailTr := TransportFunc(func(_ context.Context, _ Envelope) error {
		close(inFlightEntered)
		<-releaseInFlight
		return nil
	})
	smsTr := TransportFunc(func(_ context.Context, e Envelope) error {
		smsDelivered <- e.ID
		return nil
	})

	rec := &fakeRecorder{}
	m, err := New(db, cfg, tr,
		WithClock(clk.Now),
		WithRecorder(rec),
		WithTransport(Email, emailTr),
		WithTransport(SMS, smsTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	emailKind := Declare(Spec[string]{
		Key:      "test.run_email",
		Channels: Email,
		Subject:  func(_ context.Context, _ string) string { return "Subj" },
		Text:     func(_ context.Context, s string) string { return s },
	})
	smsSecretKind := Declare(Spec[string]{
		Key:      "test.run_secret_sms",
		Channels: SMS,
		Secret:   true,
		Text:     func(_ context.Context, s string) string { return s },
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- m.Run(ctx)
	}()

	// Queue an email that blocks inside Deliver.
	emailID, err := m.Send(context.Background(), Recipient{Channel: Email, Address: "user@confab.example"}, emailKind.With("in-flight"))
	if err != nil {
		t.Fatalf("Send email: %v", err)
	}
	<-inFlightEntered

	// Calling Run a second time while running must return ErrAlreadyRunning.
	if err := m.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Run = %v, want ErrAlreadyRunning", err)
	}

	// Queue an immediate SMS secret message while Email worker is blocked -> SMS worker delivers it independently.
	smsNowID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"},
		smsSecretKind.With("123456").NotAfter(t0.Add(5*time.Minute)))
	if err != nil {
		t.Fatalf("Send immediate SMS: %v", err)
	}
	select {
	case gotID := <-smsDelivered:
		if gotID != smsNowID {
			t.Fatalf("delivered SMS ID = %s, want %s", gotID, smsNowID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SMS worker while Email worker was blocked")
	}

	// Queue a future-scheduled Secret message that will still be Queued when Run stops.
	futureSecretID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"},
		smsSecretKind.With("future").NotBefore(t0.Add(time.Hour)).NotAfter(t0.Add(2*time.Hour)))
	if err != nil {
		t.Fatalf("Send future secret: %v", err)
	}

	// Cancel Run's ctx while emailID is still in flight, then release emailID so it completes within the grace period.
	cancel()
	close(releaseInFlight)

	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	// In-flight email finished during the grace period -> State == Sent.
	rEmail, err := m.Record(context.Background(), emailID)
	if err != nil || rEmail.State != Sent {
		t.Fatalf("in-flight email Record after Run shutdown = %+v, err=%v, want State=Sent", rEmail, err)
	}

	// Queued secret message that was not sent before Run stopped -> State == Lost.
	rLost, err := m.Record(context.Background(), futureSecretID)
	if err != nil || rLost.State != Lost {
		t.Fatalf("queued secret Record after Run shutdown = %+v, err=%v, want State=Lost", rLost, err)
	}

	// Calling Run again after it has stopped must also return ErrAlreadyRunning.
	if err := m.Run(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("Run after stop = %v, want ErrAlreadyRunning", err)
	}
}

func TestCorruptRecordAndRetentionPruning(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)
	cfg := defaultTestConfig()
	cfg.retention = time.Hour

	smsTr := newFakeTransport()
	rec := &fakeRecorder{}
	m, err := New(db, cfg, tr,
		WithClock(clk.Now),
		WithRecorder(rec),
		WithTransport(SMS, smsTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Insert corrupt bodies in bbolt and verify Flush marks each Failed (ReasonCorrupt) without halting delivery of valid messages.
	// protobuf decodes much that no Messages wrote, so two of them decode and only fail the check that a body fits its key.
	corruptID := ID("deadbeefdeadbeefdeadbeefdeadbeef")     // not protobuf: a truncated varint
	noEnvelopeID := ID("deadbeefdeadbeefdeadbeefdeadbee1")  // protobuf, but no envelope
	foreignBodyID := ID("deadbeefdeadbeefdeadbeefdeadbee2") // protobuf, but another message's envelope
	foreignBody, err := encodeBody(storedBody{Envelope: Envelope{ID: "another", To: Recipient{Channel: SMS, Address: "+201012345678"}}, FirstDueAt: t0, NextDueAt: t0})
	if err != nil {
		t.Fatalf("encodeBody: %v", err)
	}
	corruptBodies := map[ID][]byte{
		corruptID:     {0xff},
		noEnvelopeID:  {0x08, 0x01},
		foreignBodyID: foreignBody,
	}
	err = db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(defaultBucketName))
		for id, body := range corruptBodies {
			if err := putRecord(root.Bucket(recordsBucket), Record{
				ID:      id,
				Kind:    "test.corrupt",
				Channel: SMS,
				State:   Queued,
				Created: t0,
				Updated: t0,
			}); err != nil {
				return err
			}
			if err := root.Bucket(bodiesBucket).Put([]byte(id), body); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed corrupt record: %v", err)
	}

	kind := Declare(Spec[string]{
		Key:      "test.valid_sms",
		Channels: SMS,
		Text:     func(_ context.Context, s string) string { return s },
	})
	validID, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("ok"))
	if err != nil {
		t.Fatalf("Send validID: %v", err)
	}

	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	for id := range corruptBodies {
		rCorrupt, err := m.Record(context.Background(), id)
		if err != nil || rCorrupt.State != Failed || rCorrupt.Kind != "test.corrupt" || rCorrupt.Channel != SMS {
			t.Fatalf("corrupt Record %s = %+v, err=%v, want State=Failed with its kind and channel kept", id, rCorrupt, err)
		}
		if hasStoredBody(t, db, defaultBucketName, id) {
			t.Fatalf("corrupt body %s was not deleted", id)
		}
	}
	corruptEvents := 0
	for _, ev := range rec.Events() {
		if _, ok := corruptBodies[ev.ID]; ok {
			if ev.State != Failed || ev.Reason != ReasonCorrupt || ev.Kind != "test.corrupt" || ev.Channel != SMS {
				t.Fatalf("corrupt event = %+v, want Failed with ReasonCorrupt", ev)
			}
			corruptEvents++
		}
	}
	if corruptEvents != len(corruptBodies) {
		t.Fatalf("got %d corrupt events, want %d", corruptEvents, len(corruptBodies))
	}
	rValid, err := m.Record(context.Background(), validID)
	if err != nil || rValid.State != Sent {
		t.Fatalf("valid Record = %+v, err=%v, want State=Sent", rValid, err)
	}

	// Advance clock past retention (1h) and Flush -> terminal records are pruned.
	clk.Advance(61 * time.Minute)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush prune: %v", err)
	}
	if _, err := m.Record(context.Background(), validID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Record after retention = %v, want ErrNotFound", err)
	}
	for id := range corruptBodies {
		if _, err := m.Record(context.Background(), id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("corrupt Record %s after retention = %v, want ErrNotFound", id, err)
		}
	}

	// Verify RecorderFunc panic recovery does not crash Flush.
	panicVisited := false
	mPanic, err := New(db, cfg, tr,
		WithClock(clk.Now),
		WithTransport(SMS, smsTr),
		WithRecorder(RecorderFunc(func(_ context.Context, _ Event) {
			panicVisited = true
			panic("recorder panic should be recovered")
		})),
	)
	if err != nil {
		t.Fatalf("New mPanic: %v", err)
	}
	if _, err := mPanic.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("panic-test")); err != nil {
		t.Fatalf("Send panic-test: %v", err)
	}
	if err := mPanic.Flush(context.Background()); err != nil {
		t.Fatalf("Flush with panicking Recorder: %v", err)
	}
	if !panicVisited {
		t.Fatalf("expected RecorderFunc to be called")
	}
}

func TestConcurrentSendsRace(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newTestTranslator(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newTestClock(t0)

	var deliveredCount atomic.Int64
	fastTr := TransportFunc(func(_ context.Context, _ Envelope) error {
		deliveredCount.Add(1)
		return nil
	})

	m, err := New(db, defaultTestConfig(), tr,
		WithClock(clk.Now),
		WithTransport(Email, fastTr),
		WithTransport(SMS, fastTr),
		WithTransport(Push, fastTr),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ordKind := Declare(Spec[int]{
		Key:      "test.race_ordinary",
		Channels: Email,
		Subject:  func(_ context.Context, _ int) string { return "Race" },
		Text:     func(_ context.Context, _ int) string { return "Body" },
	})
	secKind := Declare(Spec[int]{
		Key:      "test.race_secret",
		Channels: SMS,
		Secret:   true,
		Text:     func(_ context.Context, _ int) string { return "Code" },
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- m.Run(ctx)
	}()

	const workers = 16
	const total = workers * 2
	ids := make([]ID, total)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			id, err := m.Send(context.Background(), Recipient{
				Channel: Email,
				Address: "user@confab.example",
			}, ordKind.With(i))
			if err != nil {
				t.Errorf("concurrent ordinary Send %d: %v", i, err)
				return
			}
			ids[i] = id
			_, _ = m.Record(context.Background(), id)
		}(i)
		go func(i int) {
			defer wg.Done()
			id, err := m.Send(context.Background(), Recipient{
				Channel: SMS,
				Address: "+201012345678",
			}, secKind.With(i).NotAfter(t0.Add(10*time.Minute)))
			if err != nil {
				t.Errorf("concurrent secret Send %d: %v", i, err)
				return
			}
			ids[workers+i] = id
			_, _ = m.Record(context.Background(), id)
		}(i)
	}
	wg.Wait()

	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Re-queue any secret message that stopped before delivery, or flush remaining due ordinary messages.
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush after Run: %v", err)
	}

	for i, id := range ids {
		if id == "" {
			t.Fatalf("slot %d has empty ID", i)
		}
		r, err := m.Record(context.Background(), id)
		if err != nil {
			t.Fatalf("Record(%s): %v", id, err)
		}
		if i < workers && r.State != Sent {
			t.Fatalf("ordinary Record(%s) State = %s, want Sent", id, r.State)
		}
		if i >= workers && r.State != Sent && r.State != Lost {
			t.Fatalf("secret Record(%s) State = %s, want Sent or Lost", id, r.State)
		}
	}
}
