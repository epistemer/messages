package messages

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/epistemer/errors"
	"go.etcd.io/bbolt"
)

const (
	baseBackoff      = time.Second
	maxBackoff       = 5 * time.Minute
	loopPollInterval = 15 * time.Millisecond
	recorderTimeout  = 5 * time.Second
)

// Recorder receives terminal state transitions from the delivery loop outside any bbolt transaction.
// One that panics is logged, and isn't told of that transition again.
type Recorder interface {
	Record(ctx context.Context, e Event)
}

// RecorderFunc adapts a function to the Recorder interface.
type RecorderFunc func(ctx context.Context, e Event)

// Record calls f(ctx, e).
func (f RecorderFunc) Record(ctx context.Context, e Event) {
	f(ctx, e)
}

// Event describes a terminal state transition of a message.
type Event struct {
	At      time.Time // Clock time of the transition.
	ID      ID        // Message ID.
	Kind    string    // Spec.Key.
	Channel Channel   // Delivery channel.
	State   State     // Sent, Failed, Expired, Cancelled, or Lost.
	Address string    // Full recipient address ONLY when Reason == ReasonUndeliverable; otherwise "".
	Subject string    // The message's WithSubject tag, or "".
	Reason  string    // Fixed reason token (ReasonUndeliverable, ReasonPermanent, ReasonRetryLimit, ReasonCorrupt, or ""); never raw transport error text.
}

// The reasons of a Failed message. They have no type of their own, so they are compared with
// Event.Reason, a string, as well as with Record.Reason, a Reason.
const (
	ReasonUndeliverable = "undeliverable"        // Transport marked the address or token Undeliverable.
	ReasonPermanent     = "permanent"            // Transport returned a Permanent error.
	ReasonRetryLimit    = "retry_limit_exceeded" // Max attempts or max retry age was exhausted.
	ReasonCorrupt       = "corrupt_record"       // Stored outbox record could not be decoded.
)

func maskAddress(ch Channel, addr string) string {
	switch ch {
	case Email:
		at := strings.LastIndexByte(addr, '@')
		if at > 0 {
			return addr[:1] + "***" + addr[at:]
		}
		if at == 0 {
			return "***" + addr
		}
		return "***"
	case SMS:
		if len(addr) >= 7 {
			return addr[:3] + "***" + addr[len(addr)-4:]
		}
		return "***"
	default:
		return "***"
	}
}

func (m *Messages) logMessage(level slog.Level, msg string, id ID, kind string, ch Channel, addr string) {
	m.log.Log(
		context.Background(),
		level,
		msg,
		"id", string(id),
		"kind", kind,
		"channel", ch.String(),
		"address", maskAddress(ch, addr),
	)
}

// logPanic logs a fault in a transport or a recorder, with where it happened. What it said may hold
// the message or an address, so only the runtime's own faults, such as an index out of range, are
// quoted. Of any other its type is named.
func (m *Messages) logPanic(msg string, id ID, kind string, ch Channel, fault any) {
	what := fmt.Sprintf("%T", fault)
	if e, ok := fault.(runtime.Error); ok {
		what = e.Error()
	}
	m.log.Error(msg, "id", string(id), "kind", kind, "channel", ch.String(), "panic", what, "stack", string(debug.Stack()))
}

// errPanicked is a transport that panicked: a fault like any other, which another try may not meet.
var errPanicked = errors.New("messages: the transport panicked")

// attempt gives a claimed message to its transport. Nobody else would recover a panic on the
// loop's goroutine: it would end the program, and again after each start until the attempts are used up.
func (m *Messages) attempt(ctx context.Context, tr Transport, task *claimedTask) (err error) {
	ctx, cancel := context.WithTimeout(ctx, task.timeout)
	defer cancel()
	defer func() {
		if fault := recover(); fault != nil {
			m.logPanic("messages: transport panicked", task.rec.ID, task.rec.Kind, task.rec.Channel, fault)
			err = errPanicked
		}
	}()
	return tr.Deliver(ctx, task.envelope)
}

type claimedTask struct {
	secret   bool
	rec      Record
	body     storedBody
	envelope Envelope
	timeout  time.Duration
}

func (m *Messages) claimNext(ch Channel) (*claimedTask, *Event, error) {
	now := m.now()
	attemptTimeout := m.cfg.MessagesAttemptTimeout()

	// 1. Check in-memory secret messages for this channel first.
	m.mu.Lock()
	var bestSecret *memItem
	for _, item := range m.secrets {
		if item.Record.Channel != ch || item.Record.State != Queued {
			continue
		}
		if item.InFlight && item.ClaimedUntil.After(now) {
			continue
		}
		expiredNow := !item.Body.NotAfter.IsZero() && !item.Body.NotAfter.After(now)
		if !expiredNow && item.Body.NextDueAt.After(now) {
			continue
		}
		if bestSecret == nil ||
			item.Body.NextDueAt.Before(bestSecret.Body.NextDueAt) ||
			(item.Body.NextDueAt.Equal(bestSecret.Body.NextDueAt) && item.Seq < bestSecret.Seq) {
			bestSecret = item
		}
	}
	if bestSecret != nil {
		addr := bestSecret.Body.Envelope.To.Address
		if !bestSecret.Body.NotAfter.IsZero() && !bestSecret.Body.NotAfter.After(now) {
			bestSecret.InFlight = false
			bestSecret.ClaimedUntil = time.Time{}
			bestSecret.Record.State = Expired
			bestSecret.Record.Updated = now
			bestSecret.Body = storedBody{}
			ev := &Event{
				At:      now,
				ID:      bestSecret.Record.ID,
				Kind:    bestSecret.Record.Kind,
				Subject: bestSecret.Record.Subject,
				Channel: ch,
				State:   Expired,
			}
			m.mu.Unlock()
			m.logMessage(slog.LevelWarn, "messages: message expired", ev.ID, ev.Kind, ch, addr)
			return nil, ev, nil
		}
		if m.pastLimits(bestSecret.Record.Attempts, bestSecret.Body.ageOrigin(), now) {
			bestSecret.InFlight = false
			bestSecret.ClaimedUntil = time.Time{}
			bestSecret.Record.State = Failed
			bestSecret.Record.Reason = ReasonRetryLimit
			bestSecret.Record.Updated = now
			bestSecret.Body = storedBody{}
			ev := &Event{
				At:      now,
				ID:      bestSecret.Record.ID,
				Kind:    bestSecret.Record.Kind,
				Subject: bestSecret.Record.Subject,
				Channel: ch,
				State:   Failed,
				Reason:  ReasonRetryLimit,
			}
			m.mu.Unlock()
			m.logMessage(slog.LevelWarn, "messages: delivery failed", ev.ID, ev.Kind, ch, addr)
			return nil, ev, nil
		}

		// Claim and increment attempt count before Deliver.
		bestSecret.InFlight = true
		bestSecret.ClaimedUntil = now.Add(attemptTimeout)
		if bestSecret.Record.Attempts == 0 {
			bestSecret.Body.FirstAttemptAt = now
		}
		bestSecret.Record.Attempts++
		bestSecret.Record.Updated = now
		env := bestSecret.Body.Envelope
		env.Attempt = bestSecret.Record.Attempts
		timeout := attemptTimeout
		if !bestSecret.Body.NotAfter.IsZero() {
			if rem := bestSecret.Body.NotAfter.Sub(now); rem < timeout {
				timeout = rem
			}
		}
		task := &claimedTask{
			secret:   true,
			rec:      bestSecret.Record,
			body:     bestSecret.Body,
			envelope: env,
			timeout:  timeout,
		}
		m.mu.Unlock()
		return task, nil, nil
	}
	m.mu.Unlock()

	// 2. Check persistent bbolt outbox for this channel.
	var (
		task       *claimedTask
		event      *Event
		loggedAddr string
		corruptID  ID
	)
	err := m.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(m.topBucket)
		rb := root.Bucket(recordsBucket)
		bb := root.Bucket(bodiesBucket)

		var (
			bestID   []byte
			bestRec  Record
			bestBody storedBody
			corrupt  []byte
		)

		c := bb.Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			b, err := decodeBody(k, v)
			if err != nil {
				corrupt = append([]byte(nil), k...)
				break
			}
			if b.Envelope.To.Channel != ch {
				continue
			}
			if b.ClaimedUntil.After(now) {
				continue
			}
			expiredNow := !b.NotAfter.IsZero() && !b.NotAfter.After(now)
			if !expiredNow && b.NextDueAt.After(now) {
				continue
			}
			rawRec := rb.Get(k)
			if rawRec == nil {
				corrupt = append([]byte(nil), k...)
				break
			}
			r, err := decodeRecord(k, rawRec)
			if err != nil {
				corrupt = append([]byte(nil), k...)
				break
			}
			if bestID == nil ||
				b.NextDueAt.Before(bestBody.NextDueAt) ||
				(b.NextDueAt.Equal(bestBody.NextDueAt) && r.Created.Before(bestRec.Created)) {
				bestID = append([]byte(nil), k...)
				bestRec = r
				bestBody = b
			}
		}

		if corrupt != nil {
			_ = bb.Delete(corrupt)
			// Keep what the record still says; a record that can't be read
			// either is replaced by one that names only the ID.
			rec := Record{ID: ID(corrupt)}
			if raw := rb.Get(corrupt); raw != nil {
				if r, err := decodeRecord(corrupt, raw); err == nil {
					rec = r
				}
			}
			rec.State = Failed
			rec.Reason = ReasonCorrupt
			rec.Updated = now
			_ = putRecord(rb, rec)
			corruptID = ID(corrupt)
			event = &Event{
				At:      now,
				ID:      corruptID,
				Kind:    rec.Kind,
				Subject: rec.Subject,
				Channel: rec.Channel,
				State:   Failed,
				Reason:  ReasonCorrupt,
			}
			return nil
		}

		if bestID == nil {
			return nil
		}

		loggedAddr = bestBody.Envelope.To.Address

		// Expiry check before delivery.
		if !bestBody.NotAfter.IsZero() && !bestBody.NotAfter.After(now) {
			bestRec.State = Expired
			bestRec.Updated = now
			if err := putRecord(rb, bestRec); err != nil {
				return err
			}
			if err := bb.Delete(bestID); err != nil {
				return err
			}
			event = &Event{
				At:      now,
				ID:      bestRec.ID,
				Kind:    bestRec.Kind,
				Subject: bestRec.Subject,
				Channel: ch,
				State:   Expired,
			}
			return nil
		}

		// Retry limit check before delivery (e.g. after crash used up attempts).
		if m.pastLimits(bestRec.Attempts, bestBody.ageOrigin(), now) {
			bestRec.State = Failed
			bestRec.Reason = ReasonRetryLimit
			bestRec.Updated = now
			if err := putRecord(rb, bestRec); err != nil {
				return err
			}
			if err := bb.Delete(bestID); err != nil {
				return err
			}
			event = &Event{
				At:      now,
				ID:      bestRec.ID,
				Kind:    bestRec.Kind,
				Subject: bestRec.Subject,
				Channel: ch,
				State:   Failed,
				Reason:  ReasonRetryLimit,
			}
			return nil
		}

		// Claim and persist incremented attempt count before Deliver.
		if bestRec.Attempts == 0 {
			bestBody.FirstAttemptAt = now
		}
		bestRec.Attempts++
		bestRec.Updated = now
		bestBody.ClaimedUntil = now.Add(attemptTimeout)
		bestBody.Envelope.Attempt = bestRec.Attempts

		if err := putRecord(rb, bestRec); err != nil {
			return err
		}
		if err := putBody(bb, bestBody); err != nil {
			return err
		}

		timeout := attemptTimeout
		if !bestBody.NotAfter.IsZero() {
			if rem := bestBody.NotAfter.Sub(now); rem < timeout {
				timeout = rem
			}
		}
		task = &claimedTask{
			secret:   false,
			rec:      bestRec,
			body:     bestBody,
			envelope: bestBody.Envelope,
			timeout:  timeout,
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if event != nil {
		if corruptID != "" {
			m.log.Error("messages: corrupt outbox record", "id", string(corruptID))
		} else if event.State == Expired {
			m.logMessage(slog.LevelWarn, "messages: message expired", event.ID, event.Kind, ch, loggedAddr)
		} else {
			m.logMessage(slog.LevelWarn, "messages: delivery failed", event.ID, event.Kind, ch, loggedAddr)
		}
	}
	return task, event, nil
}

// pastLimits reports whether a message that has made attemptsDone attempts
// may not be tried (again) at the time at. The age limit, retry.max_age,
// bounds retries only: it counts from the first attempt (ageOrigin) and
// never applies to a message nobody has tried, however long the loop was
// stopped (A6, Confab F60). NotAfter is the deadline for a message that is
// useless late.
func (m *Messages) pastLimits(attemptsDone int, ageOrigin, at time.Time) bool {
	maxAttempts := m.cfg.MessagesRetryAttempts()
	if maxAttempts > 0 && attemptsDone >= maxAttempts {
		return true
	}
	maxAge := m.cfg.MessagesRetryMaxAge()
	if maxAge > 0 && attemptsDone > 0 && !at.Before(ageOrigin.Add(maxAge)) {
		return true
	}
	return false
}

// ageOrigin is when retry.max_age starts counting: the first attempt, or the
// first due time for a body written before A6 that already has attempts.
func (b storedBody) ageOrigin() time.Time {
	if !b.FirstAttemptAt.IsZero() {
		return b.FirstAttemptAt
	}
	return b.FirstDueAt
}

func (m *Messages) nextBackoff(attempt int, err error) time.Duration {
	raw := float64(baseBackoff) * math.Pow(2, float64(attempt-1))
	if raw > float64(maxBackoff) || math.IsNaN(raw) || math.IsInf(raw, 0) {
		raw = float64(maxBackoff)
	}
	d := time.Duration(raw)
	// Equal jitter in [0.5 * d, 1.0 * d].
	half := int64(d / 2)
	if half > 0 {
		if n, rerr := rand.Int(rand.Reader, big.NewInt(half+1)); rerr == nil {
			d = time.Duration(half + n.Int64())
		}
	}
	if ra, ok := RetryDelay(err); ok && ra > d {
		d = ra
	}
	return d
}

func (m *Messages) finishTask(task *claimedTask, deliverErr error) (*Event, error) {
	now := m.now()

	var (
		terminalState State
		reason        string
		undeliverable bool
		nextDue       time.Time
	)

	if deliverErr == nil {
		terminalState = Sent
	} else if IsUndeliverable(deliverErr) {
		terminalState = Failed
		reason = ReasonUndeliverable
		undeliverable = true
	} else if IsPermanent(deliverErr) {
		terminalState = Failed
		reason = ReasonPermanent
	} else {
		backoff := m.nextBackoff(task.rec.Attempts, deliverErr)
		nextDue = now.Add(backoff)
		if !task.body.NotAfter.IsZero() && !task.body.NotAfter.After(now) {
			terminalState = Expired
		} else if m.pastLimits(task.rec.Attempts, task.body.ageOrigin(), nextDue) {
			terminalState = Failed
			reason = ReasonRetryLimit
		}
	}

	if task.secret {
		m.mu.Lock()
		item, ok := m.secrets[task.rec.ID]
		if !ok || item.Record.State != Queued {
			m.mu.Unlock()
			return nil, nil
		}
		item.InFlight = false
		item.ClaimedUntil = time.Time{}
		item.Record.Updated = now
		if terminalState != "" {
			item.Record.State = terminalState
			item.Record.Reason = Reason(reason)
			item.Body = storedBody{}
		} else {
			item.Body.NextDueAt = nextDue
		}
		m.mu.Unlock()
	} else {
		var skipped bool
		err := m.db.Update(func(tx *bbolt.Tx) error {
			root := tx.Bucket(m.topBucket)
			rb := root.Bucket(recordsBucket)
			bb := root.Bucket(bodiesBucket)
			idKey := []byte(task.rec.ID)

			rawRec := rb.Get(idKey)
			if rawRec == nil {
				skipped = true
				return nil
			}
			if current, err := decodeRecord(idKey, rawRec); err == nil && current.State != Queued {
				skipped = true
				return nil
			}

			rec := task.rec
			rec.Updated = now
			if terminalState != "" {
				rec.State = terminalState
				rec.Reason = Reason(reason)
				if err := putRecord(rb, rec); err != nil {
					return err
				}
				return bb.Delete(idKey)
			}

			body := task.body
			body.ClaimedUntil = time.Time{}
			body.NextDueAt = nextDue
			if err := putRecord(rb, rec); err != nil {
				return err
			}
			return putBody(bb, body)
		})
		if err != nil {
			return nil, err
		}
		if skipped {
			return nil, nil
		}
	}

	addr := task.envelope.To.Address
	switch terminalState {
	case Sent:
		m.logMessage(slog.LevelInfo, "messages: delivered", task.rec.ID, task.rec.Kind, task.rec.Channel, addr)
	case Expired:
		m.logMessage(slog.LevelWarn, "messages: message expired", task.rec.ID, task.rec.Kind, task.rec.Channel, addr)
	case Failed:
		m.logMessage(slog.LevelWarn, "messages: delivery failed", task.rec.ID, task.rec.Kind, task.rec.Channel, addr)
	default:
		m.logMessage(slog.LevelWarn, "messages: delivery retry scheduled", task.rec.ID, task.rec.Kind, task.rec.Channel, addr)
		return nil, nil
	}

	ev := &Event{
		At:      now,
		ID:      task.rec.ID,
		Kind:    task.rec.Kind,
		Subject: task.rec.Subject,
		Channel: task.rec.Channel,
		State:   terminalState,
		Reason:  reason,
	}
	if undeliverable {
		ev.Address = addr
	}
	return ev, nil
}

func (m *Messages) emitEvent(ctx context.Context, ev *Event) {
	if ev == nil || m.recorder == nil {
		return
	}
	defer func() {
		if fault := recover(); fault != nil {
			m.logPanic("messages: recorder panicked", ev.ID, ev.Kind, ev.Channel, fault)
		}
	}()
	baseCtx := ctx
	if baseCtx == nil || baseCtx.Err() != nil {
		baseCtx = context.Background()
	}
	rctx, cancel := context.WithTimeout(baseCtx, recorderTimeout)
	defer cancel()
	m.recorder.Record(rctx, *ev)
}

func (m *Messages) stepChannel(ctx context.Context, ch Channel, tr Transport) (bool, error) {
	task, ev, err := m.claimNext(ch)
	if err != nil {
		return false, err
	}
	if ev != nil {
		m.emitEvent(ctx, ev)
		return true, nil
	}
	if task == nil {
		return false, nil
	}

	finEv, err := m.finishTask(task, m.attempt(ctx, tr, task))
	if err != nil {
		return true, err
	}
	m.emitEvent(ctx, finEv)
	return true, nil
}

// Flush synchronously claims and delivers every currently due message across all channels and prunes expired records.
func (m *Messages) Flush(ctx context.Context) error {
	channels := []Channel{Email, SMS, Push}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		progressed := false
		for _, ch := range channels {
			tr, ok := m.transports[ch]
			if !ok || tr == nil {
				continue
			}
			did, err := m.stepChannel(ctx, ch, tr)
			if err != nil {
				return err
			}
			if did {
				progressed = true
			}
		}
		if !progressed {
			break
		}
	}
	return m.prune()
}

// Run runs per-channel worker loops until ctx is cancelled, waits up to the attempt timeout for in-flight
// deliveries to finish, marks remaining queued Secret messages as Lost, and returns nil (or ErrAlreadyRunning on a second call).
func (m *Messages) Run(ctx context.Context) error {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return ErrAlreadyRunning
	}
	m.running = true
	m.mu.Unlock()

	graceCtx, graceCancel := context.WithCancel(context.Background())
	defer graceCancel()

	var wg sync.WaitGroup
	for ch, tr := range m.transports {
		if tr == nil {
			continue
		}
		wg.Add(1)
		go func(ch Channel, tr Transport, wake <-chan struct{}) {
			defer wg.Done()
			ticker := time.NewTicker(loopPollInterval)
			defer ticker.Stop()
			for {
				for {
					if ctx.Err() != nil {
						return
					}
					did, _ := m.stepChannel(graceCtx, ch, tr)
					if !did {
						break
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-wake:
				case <-ticker.C:
				}
			}
		}(ch, tr, m.wake[ch])
	}

	<-ctx.Done()

	workersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(workersDone)
	}()

	timer := time.NewTimer(m.cfg.MessagesAttemptTimeout())
	select {
	case <-workersDone:
		timer.Stop()
	case <-timer.C:
		graceCancel()
		<-workersDone
	}

	now := m.now()
	var lostEvents []Event
	m.mu.Lock()
	for _, item := range m.secrets {
		if item.Record.State == Queued {
			item.InFlight = false
			item.ClaimedUntil = time.Time{}
			item.Record.State = Lost
			item.Record.Updated = now
			item.Body = storedBody{}
			lostEvents = append(lostEvents, Event{
				At:      now,
				ID:      item.Record.ID,
				Kind:    item.Record.Kind,
				Subject: item.Record.Subject,
				Channel: item.Record.Channel,
				State:   Lost,
			})
		}
	}
	m.mu.Unlock()

	for i := range lostEvents {
		m.emitEvent(context.Background(), &lostEvents[i])
	}
	_ = m.prune()
	return nil
}
