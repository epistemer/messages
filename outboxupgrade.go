package messages

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/epistemer/errors"
	"go.etcd.io/bbolt"
)

// outboxVersion is the layout this code writes and reads: protobuf records
// in records and bodies, and this number in meta/version (ADR 0006). An
// outbox without a version was written by messages v0.1.0 to v0.2.0, whose
// values were JSON.
const outboxVersion = 1

var versionKey = []byte("version")

// openLayout checks the layout of the outbox under root, whose buckets New
// has just created if they were missing, and upgrades a JSON outbox. It
// runs inside New's write transaction, so an upgrade happens whole or not
// at all.
func openLayout(root *bbolt.Bucket) error {
	meta := root.Bucket(metaBucket)
	v := meta.Get(versionKey)
	switch {
	case v == nil:
		if err := upgradeJSON(root); err != nil {
			return err
		}
		return meta.Put(versionKey, []byte{outboxVersion})
	case len(v) == 1 && v[0] == outboxVersion:
		return nil
	case len(v) == 1 && v[0] > outboxVersion:
		return fmt.Errorf("messages: the outbox has layout version %d, written by a newer version of messages; this one reads version %d", v[0], outboxVersion)
	}
	return fmt.Errorf("messages: the outbox's layout version %x is not one messages wrote", v)
}

// upgradeJSON rewrites, in place, every value messages v0.1.0 to v0.2.0
// stored as JSON. A value that isn't such JSON stops the upgrade, and New
// fails without changing the file.
func upgradeJSON(root *bbolt.Bucket) error {
	for _, b := range []struct {
		name    []byte
		upgrade func(key, raw []byte) ([]byte, error)
	}{
		{recordsBucket, upgradeRecord},
		{bodiesBucket, upgradeBody},
	} {
		bucket := root.Bucket(b.name)
		var keys, values [][]byte
		err := bucket.ForEach(func(k, v []byte) error {
			out, err := b.upgrade(k, v)
			if err != nil {
				return fmt.Errorf("messages: can't upgrade the outbox messages v0.2 wrote: %s/%s: %w; nothing was changed: move the file aside to start a new outbox", b.name, k, err)
			}
			keys = append(keys, append([]byte(nil), k...))
			values = append(values, out)
			return nil
		})
		if err != nil {
			return err
		}
		// bbolt's cursors don't survive a Put, so the values are replaced
		// after the walk.
		for i := range keys {
			if err := bucket.Put(keys[i], values[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// The json* types are copies of what v0.1.0 to v0.2.0 stored: Record and
// Envelope encoded with their Go field names, the body with its tags. They
// are copies so that Record and Envelope can change without changing what
// an upgrade reads.

type jsonRecord struct {
	ID       string    `json:"ID"`
	Kind     string    `json:"Kind"`
	Channel  int       `json:"Channel"`
	State    string    `json:"State"`
	Attempts int       `json:"Attempts"`
	Created  time.Time `json:"Created"`
	Updated  time.Time `json:"Updated"`
}

type jsonBody struct {
	Envelope     *jsonEnvelope `json:"envelope"`
	FirstDueAt   time.Time     `json:"first_due_at"`
	NextDueAt    time.Time     `json:"next_due_at"`
	NotAfter     time.Time     `json:"not_after"`
	ClaimedUntil time.Time     `json:"claimed_until"`
}

type jsonEnvelope struct {
	ID        string            `json:"ID"`
	MessageID string            `json:"MessageID"`
	Kind      string            `json:"Kind"`
	From      jsonSender        `json:"From"`
	To        jsonRecipient     `json:"To"`
	Subject   string            `json:"Subject"`
	Text      string            `json:"Text"`
	HTML      string            `json:"HTML"`
	Data      map[string]string `json:"Data"`
	NotAfter  time.Time         `json:"NotAfter"`
	Attempt   int               `json:"Attempt"`
}

type jsonSender struct {
	Address string `json:"Address"`
	Name    string `json:"Name"`
}

type jsonRecipient struct {
	Channel int    `json:"Channel"`
	Address string `json:"Address"`
	Name    string `json:"Name"`
	Locale  string `json:"Locale"`
}

func upgradeRecord(key, raw []byte) ([]byte, error) {
	var j jsonRecord
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, err
	}
	r := Record{
		ID:       ID(j.ID),
		Kind:     j.Kind,
		Channel:  Channel(j.Channel),
		State:    State(j.State),
		Attempts: j.Attempts,
		Created:  j.Created,
		Updated:  j.Updated,
	}
	if err := r.fits(key); err != nil {
		return nil, err
	}
	return encodeRecord(r)
}

func upgradeBody(key, raw []byte) ([]byte, error) {
	var j jsonBody
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, err
	}
	if j.Envelope == nil {
		return nil, errors.New("no envelope")
	}
	je := j.Envelope
	b := storedBody{
		Envelope: Envelope{
			ID:        ID(je.ID),
			MessageID: je.MessageID,
			Kind:      je.Kind,
			From:      Sender{Address: je.From.Address, Name: je.From.Name},
			To: Recipient{
				Channel: Channel(je.To.Channel),
				Address: je.To.Address,
				Name:    je.To.Name,
				Locale:  je.To.Locale,
			},
			Subject:  je.Subject,
			Text:     je.Text,
			HTML:     je.HTML,
			Data:     je.Data,
			NotAfter: je.NotAfter,
			Attempt:  je.Attempt,
		},
		FirstDueAt:   j.FirstDueAt,
		NextDueAt:    j.NextDueAt,
		NotAfter:     j.NotAfter,
		ClaimedUntil: j.ClaimedUntil,
	}
	if err := b.fits(key); err != nil {
		return nil, err
	}
	return encodeBody(b)
}
