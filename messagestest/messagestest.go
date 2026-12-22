package messagestest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epistemer/messages"
)

var _ messages.Transport = (*Outbox)(nil)

// Outbox is a thread-safe in-memory Transport that records delivered envelopes for tests.
type Outbox struct {
	mu   sync.Mutex
	sent []messages.Envelope
	err  error
}

// New returns an empty test Outbox.
func New() *Outbox {
	return &Outbox{}
}

// Deliver records e (or returns and consumes the error queued by Fail).
func (o *Outbox) Deliver(ctx context.Context, e messages.Envelope) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		err := o.err
		o.err = nil
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	o.sent = append(o.sent, cloneEnvelope(e))
	return nil
}

// Sent returns a copy of all envelopes successfully delivered to o in delivery order.
func (o *Outbox) Sent() []messages.Envelope {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]messages.Envelope, len(o.sent))
	for i, e := range o.sent {
		out[i] = cloneEnvelope(e)
	}
	return out
}

// Fail makes the next Deliver call fail with err, once: Deliver consumes it.
// Fail(nil) clears an error not yet consumed.
func (o *Outbox) Fail(err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.err = err
}

// Flush calls m.Flush(t.Context()) and fails t with t.Fatal if Flush returns an error.
func Flush(t testing.TB, m *messages.Messages) {
	t.Helper()
	if m == nil {
		t.Fatal("messagestest.Flush: nil Messages")
		return
	}
	if err := m.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// AssertSent fails t unless at least one envelope with Kind == kind and To.Address == to was delivered to o,
// and returns the most recently delivered matching envelope.
func AssertSent(t testing.TB, o *Outbox, kind, to string) messages.Envelope {
	t.Helper()
	if o == nil {
		t.Fatalf("messagestest.AssertSent: nil Outbox")
		return messages.Envelope{}
	}
	o.mu.Lock()
	defer o.mu.Unlock()

	for i := len(o.sent) - 1; i >= 0; i-- {
		e := o.sent[i]
		if e.Kind == kind && e.To.Address == to {
			return cloneEnvelope(e)
		}
	}

	if len(o.sent) == 0 {
		t.Fatalf("messagestest.AssertSent: no envelope delivered for kind=%q to=%q (no messages delivered)", kind, to)
		return messages.Envelope{}
	}

	delivered := make([]string, len(o.sent))
	for i, e := range o.sent {
		delivered[i] = fmt.Sprintf("[kind=%q to=%q]", e.Kind, e.To.Address)
	}
	t.Fatalf("messagestest.AssertSent: no envelope delivered for kind=%q to=%q; delivered (%d): %s",
		kind, to, len(o.sent), strings.Join(delivered, ", "))
	return messages.Envelope{}
}

// Clock is a thread-safe deterministic clock for testing NotBefore, NotAfter, claim leases, backoff, and retention.
type Clock struct {
	mu  sync.RWMutex
	now time.Time
}

// NewClock returns a Clock initialized to t.
func NewClock(t time.Time) *Clock {
	return &Clock{now: t}
}

// Now returns the clock's current time (pass c.Now to messages.WithClock).
func (c *Clock) Now() time.Time {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.now
}

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func cloneEnvelope(e messages.Envelope) messages.Envelope {
	clone := e
	if e.Data != nil {
		clone.Data = make(map[string]string, len(e.Data))
		for k, v := range e.Data {
			clone.Data[k] = v
		}
	}
	return clone
}
