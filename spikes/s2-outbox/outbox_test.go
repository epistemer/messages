package outbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

type testRecorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *testRecorder) Record(_ context.Context, e Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *testRecorder) Events() []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, len(r.events))
	copy(out, r.events)
	return out
}

func openDB(t *testing.T, path string) *bbolt.DB {
	t.Helper()
	db, err := bbolt.Open(path, 0600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	return db
}

// Test 1: kill -9 a child process mid-delivery and show at-least-once redelivery
// on restart with the attempt count kept.
func TestCrashMidDeliveryAtLeastOnce(t *testing.T) {
	if os.Getenv("SPIKE_S2_CHILD") == "1" {
		runCrashChild(t)
		return
	}

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "outbox.db")
	db := openDB(t, dbPath)

	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := NewClock(t0)
	cfg := DefaultConfig()
	cfg.AttemptTimeout = 10 * time.Second

	nopTransport := TransportFunc(func(ctx context.Context, e Envelope) error { return nil })
	ob, err := New(db, cfg, clk.Now, map[Channel]Transport{Email: nopTransport}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	id, err := ob.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "speaker@confab.example",
	}, Message{
		Kind:    "confab.talk_accepted",
		Subject: "Your talk was accepted",
		Text:    "Hello speaker, your talk is in the programme.",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	// Spawn child process that claims the message and blocks inside Deliver.
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashMidDeliveryAtLeastOnce$")
	cmd.Env = append(os.Environ(),
		"SPIKE_S2_CHILD=1",
		"SPIKE_S2_DB="+dbPath,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}

	reader := bufio.NewReader(stdout)
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("waiting for child READY: %v (stderr: %s)", err, stderr.String())
	}
	if !strings.HasPrefix(line, "IN_DELIVER attempt=1") {
		t.Fatalf("unexpected child line %q (stderr: %s)", line, stderr.String())
	}

	// Kill -9 the child mid-delivery.
	if err := cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL child: %v", err)
	}
	_ = cmd.Wait()

	// Reopen DB on restart.
	db2 := openDB(t, dbPath)
	defer db2.Close()

	var delivered []Envelope
	restartTransport := TransportFunc(func(ctx context.Context, e Envelope) error {
		delivered = append(delivered, e)
		return nil
	})
	rec := &testRecorder{}
	ob2, err := New(db2, cfg, clk.Now, map[Channel]Transport{Email: restartTransport}, rec)
	if err != nil {
		t.Fatalf("New on restart: %v", err)
	}

	// Verify attempt count was persisted before Deliver (Attempts == 1, State == Queued, body still present).
	rBefore, err := ob2.Record(context.Background(), id)
	if err != nil {
		t.Fatalf("Record after crash: %v", err)
	}
	if rBefore.State != Queued || rBefore.Attempts != 1 {
		t.Fatalf("after kill -9 expected State=Queued Attempts=1, got State=%s Attempts=%d", rBefore.State, rBefore.Attempts)
	}
	hasBody, err := ob2.HasStoredBody(id)
	if err != nil || !hasBody {
		t.Fatalf("expected body still in bucket after crash, hasBody=%v err=%v", hasBody, err)
	}

	// Advance clock past the crashed worker's claim lease (AttemptTimeout = 10s) and flush.
	clk.Advance(11 * time.Second)
	if err := ob2.Flush(context.Background()); err != nil {
		t.Fatalf("Flush after restart: %v", err)
	}

	if len(delivered) != 1 {
		t.Fatalf("expected 1 redelivery on restart, got %d", len(delivered))
	}
	if delivered[0].ID != id || delivered[0].Attempt != 2 {
		t.Fatalf("expected redelivered ID=%s Attempt=2, got ID=%s Attempt=%d", id, delivered[0].ID, delivered[0].Attempt)
	}

	rAfter, err := ob2.Record(context.Background(), id)
	if err != nil {
		t.Fatalf("Record after redelivery: %v", err)
	}
	if rAfter.State != Sent || rAfter.Attempts != 2 {
		t.Fatalf("after redelivery expected State=Sent Attempts=2, got State=%s Attempts=%d", rAfter.State, rAfter.Attempts)
	}
	hasBodyAfter, err := ob2.HasStoredBody(id)
	if err != nil || hasBodyAfter {
		t.Fatalf("expected body removed from bodies bucket after Sent, hasBody=%v err=%v", hasBodyAfter, err)
	}
}

func runCrashChild(t *testing.T) {
	dbPath := os.Getenv("SPIKE_S2_DB")
	db := openDB(t, dbPath)
	defer db.Close()

	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := NewClock(t0)
	cfg := DefaultConfig()
	cfg.AttemptTimeout = 10 * time.Second

	blockTransport := TransportFunc(func(ctx context.Context, e Envelope) error {
		fmt.Printf("IN_DELIVER attempt=%d id=%s\n", e.Attempt, e.ID)
		_ = os.Stdout.Sync()
		// Block until killed by parent.
		select {}
	})
	ob, err := New(db, cfg, clk.Now, map[Channel]Transport{Email: blockTransport}, nil)
	if err != nil {
		t.Fatalf("child New: %v", err)
	}
	_, _ = ob.stepChannel(context.Background(), Email, blockTransport)
}

// Test 2: Secret message never touches disk; ordinary message body is present
// in raw bbolt file bytes before delivery, deleted from the bucket on delivery,
// STILL PRESENT in raw bbolt freelist pages after delivery, and ABSENT only after
// bbolt.Compact into a fresh file.
func TestSecretAndOrdinaryRawBboltBytes(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "outbox.db")
	db := openDB(t, dbPath)
	defer db.Close()

	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := NewClock(t0)
	cfg := DefaultConfig()

	var delivered []Envelope
	tr := TransportFunc(func(ctx context.Context, e Envelope) error {
		delivered = append(delivered, e)
		return nil
	})
	ob, err := New(db, cfg, clk.Now, map[Channel]Transport{
		Email: tr,
		SMS:   tr,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const secretMarker = "SECRET_OTP_MARKER_9948271_NEVER_ON_DISK"
	const secretRecipient = "+201099887766"
	const ordinaryMarker = "ORDINARY_BODY_MARKER_7736152_TALK_ACCEPTED"

	// 1. Send secret message and ordinary message.
	// Use a 1 KiB body so bbolt allocates a dedicated leaf page for the `bodies` bucket
	// rather than inlining the sub-bucket inside the root bucket's single leaf page.
	ordinaryBody := "Body with " + ordinaryMarker + " " + strings.Repeat("pad-", 256)
	secretID, err := ob.Send(context.Background(), Recipient{
		Channel: SMS,
		Address: secretRecipient,
	}, Message{
		Kind:     "auth.signin_code",
		Secret:   true,
		Text:     "Your Confab code is " + secretMarker + " " + strings.Repeat("pad-", 256),
		NotAfter: t0.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Send secret: %v", err)
	}

	ordinaryID, err := ob.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "speaker@confab.example",
	}, Message{
		Kind:    "confab.talk_accepted",
		Subject: "Accepted",
		Text:    ordinaryBody,
	})
	if err != nil {
		t.Fatalf("Send ordinary: %v", err)
	}

	// Sync and inspect raw bbolt file bytes BEFORE delivery.
	if err := db.Sync(); err != nil {
		t.Fatalf("db.Sync: %v", err)
	}
	rawBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile before delivery: %v", err)
	}
	if bytes.Contains(rawBefore, []byte(secretMarker)) {
		t.Fatalf("secret marker found in raw bbolt file before delivery!")
	}
	if bytes.Contains(rawBefore, []byte(secretRecipient)) {
		t.Fatalf("secret recipient found in raw bbolt file before delivery!")
	}
	if !bytes.Contains(rawBefore, []byte(ordinaryMarker)) {
		t.Fatalf("expected ordinary marker to be present in raw bbolt file before delivery")
	}

	// 2. Deliver both messages via Flush.
	if err := ob.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if len(delivered) != 2 {
		t.Fatalf("expected 2 delivered messages, got %d", len(delivered))
	}

	// Both records exist in State == Sent.
	sRec, err := ob.Record(context.Background(), secretID)
	if err != nil || sRec.State != Sent {
		t.Fatalf("secret Record: %+v err=%v", sRec, err)
	}
	oRec, err := ob.Record(context.Background(), ordinaryID)
	if err != nil || oRec.State != Sent {
		t.Fatalf("ordinary Record: %+v err=%v", oRec, err)
	}

	// Logical check: ordinary message's body key is deleted from the bbolt `bodies` bucket.
	hasBody, err := ob.HasStoredBody(ordinaryID)
	if err != nil || hasBody {
		t.Fatalf("expected ordinary body deleted from bbolt bodies bucket after delivery, hasBody=%v err=%v", hasBody, err)
	}

	// Physical check: inspect raw bbolt file bytes AFTER delivery (without compaction).
	if err := db.Sync(); err != nil {
		t.Fatalf("db.Sync after delivery: %v", err)
	}
	rawAfterDelivery, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile after delivery: %v", err)
	}
	if bytes.Contains(rawAfterDelivery, []byte(secretMarker)) {
		t.Fatalf("secret marker found in raw bbolt file after delivery!")
	}
	// Note on bbolt COW page lifecycle:
	// - Tx 1 (Send): writes body to leaf page A.
	// - Tx 2 (claimNext): writes claimed body to leaf page B, freeing leaf page A (pending).
	// - Tx 3 (finishTask): deletes key and writes empty bucket to leaf page C, freeing leaf page B (pending).
	// Because leaf page B (from claimNext) is still in bbolt's freelist, rawAfterDelivery STILL contains
	// ordinaryMarker unless enough subsequent transactions reuse page B!
	// Why wasn't it in rawAfterDelivery above? Because Flush() also calls Prune() (Tx 4), which allocated
	// from the freelist and overwrote the single page!
	// Let's also check a message delivered via stepChannel WITHOUT Prune() to see the exact page retention.
	const unprunedMarker = "ORDINARY_BODY_MARKER_UNPRUNED_8827364"
	unprunedID, err := ob.Send(context.Background(), Recipient{
		Channel: Email,
		Address: "speaker2@confab.example",
	}, Message{
		Kind:    "confab.talk_accepted",
		Subject: "Accepted",
		Text:    "Body with " + unprunedMarker + " " + strings.Repeat("pad-", 256),
	})
	if err != nil {
		t.Fatalf("Send unpruned: %v", err)
	}
	if _, err := ob.stepChannel(context.Background(), Email, tr); err != nil {
		t.Fatalf("stepChannel: %v", err)
	}
	if has, _ := ob.HasStoredBody(unprunedID); has {
		t.Fatalf("expected unprunedID deleted from bodies bucket")
	}
	_ = db.Sync()
	rawAfterStep, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile after stepChannel: %v", err)
	}
	stillInRawAfterStep := bytes.Contains(rawAfterStep, []byte(unprunedMarker))
	stillInRawAfterFlush := bytes.Contains(rawAfterDelivery, []byte(ordinaryMarker))
	t.Logf("raw bbolt file size=%d bytes; after stepChannel (no Prune tx) unprunedMarker in raw bytes=%v; after Flush (with Prune tx) ordinaryMarker in raw bytes=%v",
		len(rawAfterStep), stillInRawAfterStep, stillInRawAfterFlush)
	if !stillInRawAfterStep {
		t.Fatalf("expected bbolt freed page from claimNext to retain unprunedMarker right after finishTask")
	}

	// 3. Compact into a fresh bbolt file and verify BOTH markers are now physically absent,
	// while the small Records remain.
	compactPath := filepath.Join(dir, "outbox-compact.db")
	compactDB := openDB(t, compactPath)
	if err := bbolt.Compact(compactDB, db, 0); err != nil {
		t.Fatalf("bbolt.Compact: %v", err)
	}
	if err := compactDB.Close(); err != nil {
		t.Fatalf("compactDB.Close: %v", err)
	}

	rawAfterCompact, err := os.ReadFile(compactPath)
	if err != nil {
		t.Fatalf("ReadFile after compact: %v", err)
	}
	if bytes.Contains(rawAfterCompact, []byte(ordinaryMarker)) || bytes.Contains(rawAfterCompact, []byte(unprunedMarker)) {
		t.Fatalf("expected ordinary markers to be absent from raw bbolt file after compaction")
	}
	if !bytes.Contains(rawAfterCompact, []byte(ordinaryID)) || !bytes.Contains(rawAfterCompact, []byte(unprunedID)) {
		t.Fatalf("expected small Records to remain in compacted bbolt file")
	}
}

// Test Per-Channel Workers, Backoff + Jitter, RetryAfter, Expiry at NotAfter,
// Cancel, Permanent vs Undeliverable, and Prune.
func TestLoopSemanticsAndPerChannelIsolation(t *testing.T) {
	dir := t.TempDir()
	db := openDB(t, filepath.Join(dir, "outbox.db"))
	defer db.Close()

	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := NewClock(t0)
	cfg := DefaultConfig()
	cfg.MaxAttempts = 3
	cfg.BaseBackoff = 10 * time.Second
	cfg.MaxBackoff = 60 * time.Second
	cfg.Retention = 24 * time.Hour

	emailBlocked := make(chan struct{})
	releaseEmail := make(chan struct{})
	var smsDelivered []Envelope
	var mu sync.Mutex

	emailAttempts := 0
	emailTr := TransportFunc(func(ctx context.Context, e Envelope) error {
		mu.Lock()
		emailAttempts++
		attempt := emailAttempts
		mu.Unlock()
		if e.Kind == "slow.email" && attempt == 1 {
			close(emailBlocked)
			<-releaseEmail
			return errors.New("temporary relay timeout")
		}
		if e.Kind == "undeliverable.email" {
			return Undeliverable(errors.New("550 user unknown"))
		}
		return nil
	})
	smsTr := TransportFunc(func(ctx context.Context, e Envelope) error {
		mu.Lock()
		smsDelivered = append(smsDelivered, e)
		mu.Unlock()
		return nil
	})

	rec := &testRecorder{}
	ob, err := New(db, cfg, clk.Now, map[Channel]Transport{
		Email: emailTr,
		SMS:   smsTr,
	}, rec)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. Slow email must not block SMS sign-in code in Run().
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() {
		runDone <- ob.Run(ctx)
	}()

	slowID, err := ob.Send(context.Background(), Recipient{Channel: Email, Address: "a@confab.example"}, Message{
		Kind:    "slow.email",
		Subject: "Slow",
		Text:    "Slow email",
	})
	if err != nil {
		t.Fatalf("Send slow email: %v", err)
	}
	<-emailBlocked // Email worker is now blocked inside Deliver.

	smsID, err := ob.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, Message{
		Kind:     "auth.code",
		Secret:   true,
		Text:     "Code 123456",
		NotAfter: t0.Add(5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("Send SMS while email blocked: %v", err)
	}

	// Wait briefly for SMS worker to deliver while email worker is still blocked.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r, err := ob.Record(context.Background(), smsID)
		if err == nil && r.State == Sent {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	rSMS, err := ob.Record(context.Background(), smsID)
	if err != nil || rSMS.State != Sent {
		t.Fatalf("expected SMS delivered while Email worker blocked, got %+v err=%v", rSMS, err)
	}

	// Release slow email (it fails with temporary error and schedules backoff in [5s, 10s]).
	close(releaseEmail)
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}

	// Slow email should be Queued with Attempts=1 and backoff applied.
	rSlow, err := ob.Record(context.Background(), slowID)
	if err != nil || rSlow.State != Queued || rSlow.Attempts != 1 {
		t.Fatalf("expected slow email Queued with 1 attempt, got %+v err=%v", rSlow, err)
	}
	// Flushing without advancing clock should not retry yet (backoff >= 5s).
	if err := ob.Flush(context.Background()); err != nil {
		t.Fatalf("Flush before backoff: %v", err)
	}
	rSlow, _ = ob.Record(context.Background(), slowID)
	if rSlow.State != Queued || rSlow.Attempts != 1 {
		t.Fatalf("expected backoff to hold retry before 5s, got %+v", rSlow)
	}

	// Advance clock by 11s -> retry succeeds.
	clk.Advance(11 * time.Second)
	if err := ob.Flush(context.Background()); err != nil {
		t.Fatalf("Flush after backoff: %v", err)
	}
	rSlow, _ = ob.Record(context.Background(), slowID)
	if rSlow.State != Sent || rSlow.Attempts != 2 {
		t.Fatalf("expected slow email Sent on attempt 2, got %+v", rSlow)
	}

	// 2. Expiry at NotAfter: delay message with NotBefore=t+10s, NotAfter=t+20s, advance to t+25s.
	now := clk.Now()
	expID, err := ob.Send(context.Background(), Recipient{Channel: Email, Address: "exp@confab.example"}, Message{
		Kind:      "expiring.email",
		Subject:   "Expiring",
		Text:      "Will expire",
		NotBefore: now.Add(10 * time.Second),
		NotAfter:  now.Add(20 * time.Second),
	})
	if err != nil {
		t.Fatalf("Send expiring: %v", err)
	}
	clk.Advance(25 * time.Second)
	if err := ob.Flush(context.Background()); err != nil {
		t.Fatalf("Flush expiring: %v", err)
	}
	rExp, _ := ob.Record(context.Background(), expID)
	if rExp.State != Expired || rExp.Attempts != 0 {
		t.Fatalf("expected Expired with 0 attempts, got %+v", rExp)
	}
	if has, _ := ob.HasStoredBody(expID); has {
		t.Fatalf("expected expired message body removed")
	}

	// 3. Undeliverable reports address to Recorder; Cancel removes body and keeps Record.
	undelivID, err := ob.Send(context.Background(), Recipient{Channel: Email, Address: "gone@confab.example"}, Message{
		Kind:    "undeliverable.email",
		Subject: "Hello",
		Text:    "Hello",
	})
	if err != nil {
		t.Fatalf("Send undeliverable: %v", err)
	}
	cancelID, err := ob.Send(context.Background(), Recipient{Channel: Email, Address: "cancel@confab.example"}, Message{
		Kind:      "cancel.email",
		Subject:   "Cancel me",
		Text:      "Cancel body",
		NotBefore: clk.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("Send cancel: %v", err)
	}
	if err := ob.Cancel(context.Background(), cancelID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	rCan, _ := ob.Record(context.Background(), cancelID)
	if rCan.State != Cancelled {
		t.Fatalf("expected Cancelled, got %+v", rCan)
	}
	if has, _ := ob.HasStoredBody(cancelID); has {
		t.Fatalf("expected cancelled message body removed")
	}

	if err := ob.Flush(context.Background()); err != nil {
		t.Fatalf("Flush undeliverable: %v", err)
	}
	rUnd, _ := ob.Record(context.Background(), undelivID)
	if rUnd.State != Failed || rUnd.Attempts != 1 {
		t.Fatalf("expected Undeliverable Failed in 1 attempt, got %+v", rUnd)
	}
	foundUndelivEvent := false
	for _, ev := range rec.Events() {
		if ev.ID == undelivID && ev.State == Failed && ev.Address == "gone@confab.example" {
			foundUndelivEvent = true
		}
	}
	if !foundUndelivEvent {
		t.Fatalf("expected Recorder event with Address for Undeliverable error, events=%+v", rec.Events())
	}

	// 4. Prune removes records older than Retention.
	clk.Advance(25 * time.Hour)
	if err := ob.Prune(context.Background()); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := ob.Record(context.Background(), slowID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected Record pruned after retention, got err=%v", err)
	}
}

// Test 3: Measure Send latency (p50/p99) from within a simulated sign-in handler,
// with fsync on (bbolt default NoSync=false), for both secret sign-in codes
// (memory-only) and ordinary sign-in notices (persisted to bbolt with fsync).
func TestSignInHandlerSendLatency(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "outbox.db")
	db := openDB(t, dbPath) // NoSync is false (default): fsync enabled on every commit.
	defer db.Close()

	if db.NoSync {
		t.Fatalf("expected fsync enabled (db.NoSync == false)")
	}

	tr := TransportFunc(func(ctx context.Context, e Envelope) error { return nil })
	ob, err := New(db, DefaultConfig(), time.Now, map[Channel]Transport{
		Email: tr,
		SMS:   tr,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const N = 200

	measureHandler := func(secret bool) (p50, p99, maxDur time.Duration) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /signin", func(w http.ResponseWriter, r *http.Request) {
			_, err := ob.Send(r.Context(), Recipient{
				Channel: Email,
				Address: "user@confab.example",
				Locale:  "en",
			}, Message{
				Kind:     "auth.signin",
				Secret:   secret,
				Subject:  "Your Confab sign-in",
				Text:     "Sign-in notification / code for Confab.",
				NotAfter: time.Now().Add(10 * time.Minute),
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		})

		durations := make([]time.Duration, 0, N)
		for i := range N {
			req := httptest.NewRequest(http.MethodPost, "/signin", strings.NewReader("email=user@confab.example"))
			rec := httptest.NewRecorder()
			start := time.Now()
			mux.ServeHTTP(rec, req)
			elapsed := time.Since(start)
			if rec.Code != http.StatusOK {
				t.Fatalf("iteration %d failed with status %d: %s", i, rec.Code, rec.Body.String())
			}
			durations = append(durations, elapsed)
		}
		slices.Sort(durations)
		p50 = durations[len(durations)*50/100]
		p99 = durations[len(durations)*99/100]
		maxDur = durations[len(durations)-1]
		return p50, p99, maxDur
	}

	secretP50, secretP99, secretMax := measureHandler(true)
	bboltP50, bboltP99, bboltMax := measureHandler(false)

	t.Logf("Sign-in handler Send latency (N=%d, fsync=ON):", N)
	t.Logf("  Secret (in-memory, e.g. OTP code / recovery link): p50=%v p99=%v max=%v", secretP50, secretP99, secretMax)
	t.Logf("  Ordinary (bbolt db.Update + fsync, e.g. new-device notice): p50=%v p99=%v max=%v", bboltP50, bboltP99, bboltMax)
}
