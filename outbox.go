package messages

import (
	"context"
	"encoding/json"
	"time"

	"github.com/epistemer/errors"
	"go.etcd.io/bbolt"
)

var (
	recordsBucket = []byte("records")
	bodiesBucket  = []byte("bodies")
)

type storedBody struct {
	Envelope     Envelope  `json:"envelope"`
	FirstDueAt   time.Time `json:"first_due_at"`
	NextDueAt    time.Time `json:"next_due_at"`
	NotAfter     time.Time `json:"not_after"`
	ClaimedUntil time.Time `json:"claimed_until"`
}

type memItem struct {
	Seq          uint64
	Record       Record
	Body         storedBody
	InFlight     bool
	ClaimedUntil time.Time
}

// Record returns the current delivery metadata for id without its body or recipient address, or ErrNotFound.
func (m *Messages) Record(ctx context.Context, id ID) (Record, error) {
	if id == "" {
		return Record{}, ErrNotFound
	}

	m.mu.Lock()
	if item, ok := m.secrets[id]; ok {
		rec := item.Record
		m.mu.Unlock()
		return rec, nil
	}
	m.mu.Unlock()

	var rec Record
	err := m.db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket(m.topBucket)
		if root == nil {
			return ErrNotFound
		}
		raw := root.Bucket(recordsBucket).Get([]byte(id))
		if raw == nil {
			return ErrNotFound
		}
		return json.Unmarshal(raw, &rec)
	})
	if err != nil {
		return Record{}, err
	}
	return rec, nil
}

// Cancel withdraws a Queued message that is not currently claimed in flight, deleting its stored body;
// it returns ErrNotFound if id is unknown or ErrNotQueued if the message is in flight or past Queued.
func (m *Messages) Cancel(ctx context.Context, id ID) error {
	if id == "" {
		return ErrNotFound
	}
	now := m.now()

	m.mu.Lock()
	if item, ok := m.secrets[id]; ok {
		if item.Record.State != Queued || (item.InFlight && item.ClaimedUntil.After(now)) {
			m.mu.Unlock()
			return ErrNotQueued
		}
		item.Record.State = Cancelled
		item.Record.Updated = now
		item.Body = storedBody{}
		ev := Event{
			At:      now,
			ID:      id,
			Kind:    item.Record.Kind,
			Channel: item.Record.Channel,
			State:   Cancelled,
		}
		m.mu.Unlock()
		m.emitEvent(ctx, &ev)
		return nil
	}
	m.mu.Unlock()

	var ev *Event
	err := m.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(m.topBucket)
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
		if err := bb.Delete([]byte(id)); err != nil {
			return err
		}
		ev = &Event{
			At:      now,
			ID:      id,
			Kind:    rec.Kind,
			Channel: rec.Channel,
			State:   Cancelled,
		}
		return nil
	})
	if err != nil {
		return err
	}
	m.emitEvent(ctx, ev)
	return nil
}

// Compact compacts the outbox bbolt file into dst using bbolt.Compact to reclaim freed pages containing deleted ordinary message bodies (ADR 0003).
func (m *Messages) Compact(dst *bbolt.DB) error {
	if dst == nil {
		return errors.New("messages: destination db is nil")
	}
	return bbolt.Compact(dst, m.db, 0)
}

func (m *Messages) prune() error {
	retention := m.cfg.MessagesRetention()
	if retention <= 0 {
		return nil
	}
	cutoff := m.now().Add(-retention)

	m.mu.Lock()
	for id, item := range m.secrets {
		if item.Record.State != Queued && !item.Record.Updated.After(cutoff) {
			delete(m.secrets, id)
		}
	}
	m.mu.Unlock()

	return m.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(m.topBucket)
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
