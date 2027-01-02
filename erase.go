package messages

import (
	"context"

	"go.etcd.io/bbolt"
)

// eraseBatch is how many records Erase looks at, and deletes at most, in one transaction.
const eraseBatch = 500

// Erase removes every message tagged with subject (Message.WithSubject), whatever became of it, and
// returns how many: for when the app forgets somebody. With the Record goes the stored body, which holds
// the address, the name and the text while a message is waiting; after that only the Record is left, and
// the tag is all in it that leads to a person. So a message sent without a tag isn't found: nothing says
// whose it is.
//
// A message that is waiting is never sent. One that is being sent at this moment may still arrive, and
// isn't tried again. Record and Cancel answer ErrNotFound for all of them, and the Recorder is told of
// none, so that nothing about the subject is written anew: only the Event of a message that ended just
// before Erase may still be on its way. A message sent while Erase runs may stay, so stop sending to the
// subject first.
//
// It deletes a few hundred records to a transaction, so that sending goes on beside it. When ctx ends it
// returns ctx's error and how many were erased until then. Call it again, then or at any time: what is
// gone is gone. An empty subject, or one that WithSubject wouldn't take, is ErrInvalidSubject.
//
// As with every deletion, bbolt keeps the bytes in free pages until it writes over them: Compact leaves
// them behind. It must not be called inside an open write transaction on the outbox's bbolt.DB.
func (m *Messages) Erase(ctx context.Context, subject string) (int, error) {
	if subject == "" {
		return 0, ErrInvalidSubject // or every message without a tag would go
	}
	if err := checkSubject(subject); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	erased := 0
	m.mu.Lock()
	for id, item := range m.secrets {
		if item.Record.Subject == subject {
			delete(m.secrets, id)
			erased++
		}
	}
	m.mu.Unlock()

	var last []byte // the record that the previous batch ended with
	for {
		ids, next, err := m.taggedAfter(last, subject)
		if err != nil {
			return erased, err
		}
		if len(ids) > 0 {
			n := 0
			err := m.db.Update(func(tx *bbolt.Tx) error {
				root := tx.Bucket(m.topBucket)
				rb, bb := root.Bucket(recordsBucket), root.Bucket(bodiesBucket)
				for _, id := range ids {
					if rb.Get(id) == nil {
						continue // pruned since
					}
					if err := rb.Delete(id); err != nil {
						return err
					}
					if err := bb.Delete(id); err != nil {
						return err
					}
					n++
				}
				return nil
			})
			if err != nil {
				return erased, err
			}
			erased += n
		}
		if next == nil {
			return erased, nil
		}
		last = next
		if err := ctx.Err(); err != nil {
			return erased, err
		}
	}
}

// taggedAfter looks at the next eraseBatch records after last, and returns the keys of those tagged
// with subject, and the last key it looked at, or nil when there are no more.
func (m *Messages) taggedAfter(last []byte, subject string) (ids [][]byte, next []byte, err error) {
	err = m.db.View(func(tx *bbolt.Tx) error {
		c := tx.Bucket(m.topBucket).Bucket(recordsBucket).Cursor()
		k, v := c.First()
		if last != nil {
			if k, v = c.Seek(last); k != nil && string(k) == string(last) {
				k, v = c.Next()
			}
		}
		for n := 0; k != nil; k, v = c.Next() {
			if subjectOf(v) == subject {
				ids = append(ids, append([]byte(nil), k...))
			}
			if n++; n == eraseBatch {
				next = append([]byte(nil), k...)
				return nil
			}
		}
		return nil
	})
	return ids, next, err
}
