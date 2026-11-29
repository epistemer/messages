package outbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"sync"
	"time"

	"go.etcd.io/bbolt"
)

type ID string

type Channel int

const (
	Email Channel = 1 << iota
	SMS
)

func (c Channel) String() string {
	switch c {
	case Email:
		return "email"
	case SMS:
		return "sms"
	default:
		return fmt.Sprintf("channel(%d)", int(c))
	}
}

type State string

const (
	Queued    State = "queued"
	Sent      State = "sent"
	Failed    State = "failed"
	Expired   State = "expired"
	Cancelled State = "cancelled"
	Lost      State = "lost"
)

var (
	ErrNotFound  = errors.New("outbox: message not found")
	ErrNotQueued = errors.New("outbox: message not queued")
)

type Recipient struct {
	Channel Channel `json:"channel"`
	Address string  `json:"address"`
	Name    string  `json:"name,omitempty"`
	Locale  string  `json:"locale,omitempty"`
}

type Message struct {
	Kind      string
	Secret    bool
	Subject   string
	Text      string
	HTML      string
	NotBefore time.Time
	NotAfter  time.Time
}

type Envelope struct {
	ID        ID        `json:"id"`
	MessageID string    `json:"message_id"`
	Kind      string    `json:"kind"`
	To        Recipient `json:"to"`
	Subject   string    `json:"subject"`
	Text      string    `json:"text"`
	HTML      string    `json:"html,omitempty"`
	Attempt   int       `json:"attempt"`
}

type Record struct {
	ID       ID        `json:"id"`
	Kind     string    `json:"kind"`
	Channel  Channel   `json:"channel"`
	State    State     `json:"state"`
	Attempts int       `json:"attempts"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
}

type Transport interface {
	Deliver(ctx context.Context, e Envelope) error
}

type TransportFunc func(ctx context.Context, e Envelope) error

func (f TransportFunc) Deliver(ctx context.Context, e Envelope) error {
	return f(ctx, e)
}

type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err: err}
}

func IsPermanent(err error) bool {
	var p permanentError
	var u undeliverableError
	return errors.As(err, &p) || errors.As(err, &u)
}

type undeliverableError struct{ err error }

func (e undeliverableError) Error() string { return e.err.Error() }
func (e undeliverableError) Unwrap() error { return e.err }

func Undeliverable(err error) error {
	if err == nil {
		return nil
	}
	return undeliverableError{err: err}
}

func IsUndeliverable(err error) bool {
	var u undeliverableError
	return errors.As(err, &u)
}

type retryAfterError struct {
	d   time.Duration
	err error
}

func (e retryAfterError) Error() string { return e.err.Error() }
func (e retryAfterError) Unwrap() error { return e.err }

func RetryAfter(d time.Duration, err error) error {
	if err == nil {
		return nil
	}
	return retryAfterError{d: d, err: err}
}

type Event struct {
	At      time.Time
	ID      ID
	Kind    string
	Channel Channel
	State   State
	Address string
	Reason  string
}

type Recorder interface {
	Record(ctx context.Context, e Event)
}

type Config struct {
	MaxAttempts    int
	MaxAge         time.Duration
	BaseBackoff    time.Duration
	MaxBackoff     time.Duration
	AttemptTimeout time.Duration
	Retention      time.Duration
	PollInterval   time.Duration
}

func DefaultConfig() Config {
	return Config{
		MaxAttempts:    5,
		MaxAge:         24 * time.Hour,
		BaseBackoff:    time.Second,
		MaxBackoff:     5 * time.Minute,
		AttemptTimeout: 30 * time.Second,
		Retention:      7 * 24 * time.Hour,
		PollInterval:   20 * time.Millisecond,
	}
}

type Clock struct {
	mu  sync.Mutex
	now time.Time
}

func NewClock(t time.Time) *Clock {
	return &Clock{now: t}
}

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type storedBody struct {
	Envelope     Envelope  `json:"envelope"`
	FirstDueAt   time.Time `json:"first_due_at"`
	NextDueAt    time.Time `json:"next_due_at"`
	NotAfter     time.Time `json:"not_after"`
	ClaimedUntil time.Time `json:"claimed_until"`
}

type memItem struct {
	Record       Record
	Body         storedBody
	InFlight     bool
	ClaimedUntil time.Time
}

var (
	topBucket     = []byte("messages")
	recordsBucket = []byte("records")
	bodiesBucket  = []byte("bodies")
)

type Outbox struct {
	db         *bbolt.DB
	cfg        Config
	now        func() time.Time
	transports map[Channel]Transport
	recorder   Recorder
	wake       map[Channel]chan struct{}

	mu      sync.Mutex
	running bool
	secrets map[ID]*memItem
}

func New(db *bbolt.DB, cfg Config, now func() time.Time, transports map[Channel]Transport, rec Recorder) (*Outbox, error) {
	if now == nil {
		now = time.Now
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 5
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = time.Second
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = 5 * time.Minute
	}
	if cfg.AttemptTimeout <= 0 {
		cfg.AttemptTimeout = 30 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 20 * time.Millisecond
	}

	err := db.Update(func(tx *bbolt.Tx) error {
		root, err := tx.CreateBucketIfNotExists(topBucket)
		if err != nil {
			return err
		}
		if _, err := root.CreateBucketIfNotExists(recordsBucket); err != nil {
			return err
		}
		if _, err := root.CreateBucketIfNotExists(bodiesBucket); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	wake := make(map[Channel]chan struct{}, len(transports))
	for ch := range transports {
		wake[ch] = make(chan struct{}, 1)
	}

	return &Outbox{
		db:         db,
		cfg:        cfg,
		now:        now,
		transports: transports,
		recorder:   rec,
		wake:       wake,
		secrets:    make(map[ID]*memItem),
	}, nil
}

func newID() (ID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ID(hex.EncodeToString(b[:])), nil
}

func (o *Outbox) notify(ch Channel) {
	if w, ok := o.wake[ch]; ok {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

func (o *Outbox) Send(ctx context.Context, to Recipient, msg Message) (ID, error) {
	if _, ok := o.transports[to.Channel]; !ok {
		return "", fmt.Errorf("outbox: no transport for channel %s", to.Channel)
	}
	now := o.now()
	if msg.Secret && msg.NotAfter.IsZero() {
		return "", errors.New("outbox: secret message requires NotAfter")
	}
	if !msg.NotAfter.IsZero() && !msg.NotAfter.After(now) {
		return "", errors.New("outbox: NotAfter already past")
	}
	if !msg.NotAfter.IsZero() && !msg.NotBefore.IsZero() && !msg.NotAfter.After(msg.NotBefore) {
		return "", errors.New("outbox: NotAfter must be after NotBefore")
	}

	id, err := newID()
	if err != nil {
		return "", err
	}

	firstDue := now
	if msg.NotBefore.After(now) {
		firstDue = msg.NotBefore
	}

	rec := Record{
		ID:       id,
		Kind:     msg.Kind,
		Channel:  to.Channel,
		State:    Queued,
		Attempts: 0,
		Created:  now,
		Updated:  now,
	}
	body := storedBody{
		Envelope: Envelope{
			ID:        id,
			MessageID: fmt.Sprintf("<%s@confab.example>", id),
			Kind:      msg.Kind,
			To:        to,
			Subject:   msg.Subject,
			Text:      msg.Text,
			HTML:      msg.HTML,
		},
		FirstDueAt: firstDue,
		NextDueAt:  firstDue,
		NotAfter:   msg.NotAfter,
	}

	if msg.Secret {
		o.mu.Lock()
		o.secrets[id] = &memItem{
			Record: rec,
			Body:   body,
		}
		o.mu.Unlock()
		o.notify(to.Channel)
		return id, nil
	}

	recBytes, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return "", err
	}

	err = o.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
		if err := root.Bucket(recordsBucket).Put([]byte(id), recBytes); err != nil {
			return err
		}
		return root.Bucket(bodiesBucket).Put([]byte(id), bodyBytes)
	})
	if err != nil {
		return "", err
	}

	o.notify(to.Channel)
	return id, nil
}

func (o *Outbox) Cancel(ctx context.Context, id ID) error {
	now := o.now()

	o.mu.Lock()
	if item, ok := o.secrets[id]; ok {
		if item.Record.State != Queued || item.InFlight {
			o.mu.Unlock()
			return ErrNotQueued
		}
		item.Record.State = Cancelled
		item.Record.Updated = now
		item.Body = storedBody{}
		o.mu.Unlock()
		return nil
	}
	o.mu.Unlock()

	return o.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
		rb := root.Bucket(recordsBucket)
		bb := root.Bucket(bodiesBucket)

		rawRec := rb.Get([]byte(id))
		if rawRec == nil {
			return ErrNotFound
		}
		var rec Record
		if err := json.Unmarshal(rawRec, &rec); err != nil {
			return err
		}
		if rec.State != Queued {
			return ErrNotQueued
		}
		if rawBody := bb.Get([]byte(id)); rawBody != nil {
			var b storedBody
			if err := json.Unmarshal(rawBody, &b); err == nil && b.ClaimedUntil.After(now) {
				return ErrNotQueued
			}
		}

		rec.State = Cancelled
		rec.Updated = now
		updatedRec, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := rb.Put([]byte(id), updatedRec); err != nil {
			return err
		}
		return bb.Delete([]byte(id))
	})
}

func (o *Outbox) Record(ctx context.Context, id ID) (Record, error) {
	o.mu.Lock()
	if item, ok := o.secrets[id]; ok {
		rec := item.Record
		o.mu.Unlock()
		return rec, nil
	}
	o.mu.Unlock()

	var rec Record
	err := o.db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
		raw := root.Bucket(recordsBucket).Get([]byte(id))
		if raw == nil {
			return ErrNotFound
		}
		return json.Unmarshal(raw, &rec)
	})
	return rec, err
}

func (o *Outbox) HasStoredBody(id ID) (bool, error) {
	var found bool
	err := o.db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
		found = root.Bucket(bodiesBucket).Get([]byte(id)) != nil
		return nil
	})
	return found, err
}

type claimedTask struct {
	secret   bool
	rec      Record
	body     storedBody
	envelope Envelope
	deadline time.Time
}

func (o *Outbox) claimNext(ch Channel) (*claimedTask, *Event, error) {
	now := o.now()

	// 1. Check in-memory secret messages for this channel first.
	o.mu.Lock()
	var bestSecret *memItem
	for _, item := range o.secrets {
		if item.Record.Channel != ch || item.Record.State != Queued {
			continue
		}
		if item.InFlight && item.ClaimedUntil.After(now) {
			continue
		}
		if item.Body.NextDueAt.After(now) {
			continue
		}
		if bestSecret == nil || item.Body.NextDueAt.Before(bestSecret.Body.NextDueAt) {
			bestSecret = item
		}
	}
	if bestSecret != nil {
		// Check expiry or retry limits before claiming.
		if !bestSecret.Body.NotAfter.IsZero() && !bestSecret.Body.NotAfter.After(now) {
			bestSecret.Record.State = Expired
			bestSecret.Record.Updated = now
			bestSecret.Body = storedBody{}
			ev := &Event{
				At:      now,
				ID:      bestSecret.Record.ID,
				Kind:    bestSecret.Record.Kind,
				Channel: ch,
				State:   Expired,
			}
			o.mu.Unlock()
			return nil, ev, nil
		}
		if o.pastLimits(bestSecret.Record.Attempts, bestSecret.Body.FirstDueAt, now) {
			bestSecret.Record.State = Failed
			bestSecret.Record.Updated = now
			bestSecret.Body = storedBody{}
			ev := &Event{
				At:      now,
				ID:      bestSecret.Record.ID,
				Kind:    bestSecret.Record.Kind,
				Channel: ch,
				State:   Failed,
				Reason:  "retry_limit_exceeded",
			}
			o.mu.Unlock()
			return nil, ev, nil
		}

		// Claim and increment attempt count BEFORE Deliver.
		bestSecret.InFlight = true
		bestSecret.ClaimedUntil = now.Add(o.cfg.AttemptTimeout)
		bestSecret.Record.Attempts++
		bestSecret.Record.Updated = now
		env := bestSecret.Body.Envelope
		env.Attempt = bestSecret.Record.Attempts
		deadline := bestSecret.ClaimedUntil
		if !bestSecret.Body.NotAfter.IsZero() && bestSecret.Body.NotAfter.Before(deadline) {
			deadline = bestSecret.Body.NotAfter
		}
		task := &claimedTask{
			secret:   true,
			rec:      bestSecret.Record,
			body:     bestSecret.Body,
			envelope: env,
			deadline: deadline,
		}
		o.mu.Unlock()
		return task, nil, nil
	}
	o.mu.Unlock()

	// 2. Check persistent bbolt outbox for this channel.
	var (
		task  *claimedTask
		event *Event
	)
	err := o.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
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
			var b storedBody
			if err := json.Unmarshal(v, &b); err != nil {
				corrupt = append([]byte(nil), k...)
				break
			}
			if b.Envelope.To.Channel != ch {
				continue
			}
			if b.ClaimedUntil.After(now) {
				continue
			}
			if b.NextDueAt.After(now) {
				continue
			}
			rawRec := rb.Get(k)
			if rawRec == nil {
				corrupt = append([]byte(nil), k...)
				break
			}
			var r Record
			if err := json.Unmarshal(rawRec, &r); err != nil {
				corrupt = append([]byte(nil), k...)
				break
			}
			if bestID == nil || b.NextDueAt.Before(bestBody.NextDueAt) {
				bestID = append([]byte(nil), k...)
				bestRec = r
				bestBody = b
			}
		}

		if corrupt != nil {
			_ = bb.Delete(corrupt)
			rec := Record{
				ID:      ID(corrupt),
				State:   Failed,
				Updated: now,
			}
			if raw := rb.Get(corrupt); raw != nil {
				_ = json.Unmarshal(raw, &rec)
				rec.State = Failed
				rec.Updated = now
			}
			if b, err := json.Marshal(rec); err == nil {
				_ = rb.Put(corrupt, b)
			}
			event = &Event{
				At:     now,
				ID:     ID(corrupt),
				State:  Failed,
				Reason: "corrupt_record",
			}
			return nil
		}

		if bestID == nil {
			return nil
		}

		// Expiry check before delivery.
		if !bestBody.NotAfter.IsZero() && !bestBody.NotAfter.After(now) {
			bestRec.State = Expired
			bestRec.Updated = now
			recBytes, err := json.Marshal(bestRec)
			if err != nil {
				return err
			}
			if err := rb.Put(bestID, recBytes); err != nil {
				return err
			}
			if err := bb.Delete(bestID); err != nil {
				return err
			}
			event = &Event{
				At:      now,
				ID:      bestRec.ID,
				Kind:    bestRec.Kind,
				Channel: ch,
				State:   Expired,
			}
			return nil
		}

		// Retry limit check before delivery (e.g. after crash used up attempts).
		if o.pastLimits(bestRec.Attempts, bestBody.FirstDueAt, now) {
			bestRec.State = Failed
			bestRec.Updated = now
			recBytes, err := json.Marshal(bestRec)
			if err != nil {
				return err
			}
			if err := rb.Put(bestID, recBytes); err != nil {
				return err
			}
			if err := bb.Delete(bestID); err != nil {
				return err
			}
			event = &Event{
				At:      now,
				ID:      bestRec.ID,
				Kind:    bestRec.Kind,
				Channel: ch,
				State:   Failed,
				Reason:  "retry_limit_exceeded",
			}
			return nil
		}

		// Claim and persist incremented attempt count BEFORE Deliver.
		bestRec.Attempts++
		bestRec.Updated = now
		bestBody.ClaimedUntil = now.Add(o.cfg.AttemptTimeout)
		bestBody.Envelope.Attempt = bestRec.Attempts

		recBytes, err := json.Marshal(bestRec)
		if err != nil {
			return err
		}
		bodyBytes, err := json.Marshal(bestBody)
		if err != nil {
			return err
		}
		if err := rb.Put(bestID, recBytes); err != nil {
			return err
		}
		if err := bb.Put(bestID, bodyBytes); err != nil {
			return err
		}

		deadline := bestBody.ClaimedUntil
		if !bestBody.NotAfter.IsZero() && bestBody.NotAfter.Before(deadline) {
			deadline = bestBody.NotAfter
		}
		task = &claimedTask{
			secret:   false,
			rec:      bestRec,
			body:     bestBody,
			envelope: bestBody.Envelope,
			deadline: deadline,
		}
		return nil
	})
	return task, event, err
}

func (o *Outbox) pastLimits(attemptsDone int, firstDue, now time.Time) bool {
	if o.cfg.MaxAttempts > 0 && attemptsDone >= o.cfg.MaxAttempts {
		return true
	}
	if o.cfg.MaxAge > 0 && !now.Before(firstDue.Add(o.cfg.MaxAge)) {
		return true
	}
	return false
}

func (o *Outbox) nextBackoff(attempt int, err error) time.Duration {
	exp := math.Pow(2, float64(attempt-1))
	d := time.Duration(float64(o.cfg.BaseBackoff) * exp)
	if d > o.cfg.MaxBackoff {
		d = o.cfg.MaxBackoff
	}
	// Equal jitter: [0.5 * d, 1.0 * d]
	half := int64(d / 2)
	if half > 0 {
		if n, rerr := rand.Int(rand.Reader, big.NewInt(half+1)); rerr == nil {
			d = time.Duration(half + n.Int64())
		}
	}
	var ra retryAfterError
	if errors.As(err, &ra) && ra.d > d {
		d = ra.d
	}
	return d
}

func (o *Outbox) finishTask(ctx context.Context, task *claimedTask, deliverErr error) (*Event, error) {
	now := o.now()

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
		reason = "undeliverable"
		undeliverable = true
	} else if IsPermanent(deliverErr) {
		terminalState = Failed
		reason = "permanent"
	} else {
		backoff := o.nextBackoff(task.rec.Attempts, deliverErr)
		nextDue = now.Add(backoff)
		if !task.body.NotAfter.IsZero() && !task.body.NotAfter.After(now) {
			terminalState = Expired
		} else if o.pastLimits(task.rec.Attempts, task.body.FirstDueAt, nextDue) {
			terminalState = Failed
			reason = "retry_limit_exceeded"
		}
	}

	if task.secret {
		o.mu.Lock()
		item, ok := o.secrets[task.rec.ID]
		if ok {
			item.InFlight = false
			item.ClaimedUntil = time.Time{}
			item.Record.Updated = now
			if terminalState != "" {
				item.Record.State = terminalState
				item.Body = storedBody{}
			} else {
				item.Body.NextDueAt = nextDue
			}
		}
		o.mu.Unlock()
	} else {
		err := o.db.Update(func(tx *bbolt.Tx) error {
			root := tx.Bucket(topBucket)
			rb := root.Bucket(recordsBucket)
			bb := root.Bucket(bodiesBucket)
			idKey := []byte(task.rec.ID)

			rec := task.rec
			rec.Updated = now
			if terminalState != "" {
				rec.State = terminalState
				recBytes, err := json.Marshal(rec)
				if err != nil {
					return err
				}
				if err := rb.Put(idKey, recBytes); err != nil {
					return err
				}
				return bb.Delete(idKey)
			}

			body := task.body
			body.ClaimedUntil = time.Time{}
			body.NextDueAt = nextDue
			recBytes, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			bodyBytes, err := json.Marshal(body)
			if err != nil {
				return err
			}
			if err := rb.Put(idKey, recBytes); err != nil {
				return err
			}
			return bb.Put(idKey, bodyBytes)
		})
		if err != nil {
			return nil, err
		}
	}

	if terminalState == "" {
		return nil, nil
	}
	ev := &Event{
		At:      now,
		ID:      task.rec.ID,
		Kind:    task.rec.Kind,
		Channel: task.rec.Channel,
		State:   terminalState,
		Reason:  reason,
	}
	if undeliverable {
		ev.Address = task.envelope.To.Address
	}
	return ev, nil
}

func (o *Outbox) emitEvent(ctx context.Context, ev *Event) {
	if ev == nil || o.recorder == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	o.recorder.Record(rctx, *ev)
}

func (o *Outbox) stepChannel(ctx context.Context, ch Channel, tr Transport) (bool, error) {
	task, ev, err := o.claimNext(ch)
	if err != nil {
		return false, err
	}
	if ev != nil {
		o.emitEvent(ctx, ev)
		return true, nil
	}
	if task == nil {
		return false, nil
	}

	dctx, cancel := context.WithDeadline(ctx, task.deadline)
	deliverErr := tr.Deliver(dctx, task.envelope)
	cancel()

	finEv, err := o.finishTask(ctx, task, deliverErr)
	if err != nil {
		return true, err
	}
	o.emitEvent(ctx, finEv)
	return true, nil
}

func (o *Outbox) Prune(ctx context.Context) error {
	if o.cfg.Retention <= 0 {
		return nil
	}
	cutoff := o.now().Add(-o.cfg.Retention)

	o.mu.Lock()
	for id, item := range o.secrets {
		if item.Record.State != Queued && !item.Record.Updated.After(cutoff) {
			delete(o.secrets, id)
		}
	}
	o.mu.Unlock()

	return o.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
		rb := root.Bucket(recordsBucket)
		c := rb.Cursor()
		var toDelete [][]byte
		for k, v := c.First(); k != nil; k, v = c.Next() {
			var rec Record
			if err := json.Unmarshal(v, &rec); err != nil {
				continue
			}
			if rec.State != Queued && !rec.Updated.After(cutoff) {
				toDelete = append(toDelete, append([]byte(nil), k...))
			}
		}
		for _, k := range toDelete {
			if err := rb.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

func (o *Outbox) Flush(ctx context.Context) error {
	for {
		progressed := false
		for ch, tr := range o.transports {
			did, err := o.stepChannel(ctx, ch, tr)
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
	return o.Prune(ctx)
}

func (o *Outbox) Run(ctx context.Context) error {
	o.mu.Lock()
	if o.running {
		o.mu.Unlock()
		return errors.New("outbox: Run already called")
	}
	o.running = true
	o.mu.Unlock()

	var wg sync.WaitGroup
	for ch, tr := range o.transports {
		wg.Add(1)
		go func(ch Channel, tr Transport, wake <-chan struct{}) {
			defer wg.Done()
			ticker := time.NewTicker(o.cfg.PollInterval)
			defer ticker.Stop()
			for {
				for {
					if ctx.Err() != nil {
						return
					}
					did, _ := o.stepChannel(context.Background(), ch, tr)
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
		}(ch, tr, o.wake[ch])
	}

	<-ctx.Done()
	wg.Wait()

	// Secret messages still queued when the loop stops become Lost (§5.4).
	now := o.now()
	o.mu.Lock()
	for _, item := range o.secrets {
		if item.Record.State == Queued {
			item.Record.State = Lost
			item.Record.Updated = now
			item.Body = storedBody{}
		}
	}
	o.mu.Unlock()
	return nil
}
