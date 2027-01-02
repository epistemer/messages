package messages

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/messages/internal/storepb"
	"go.etcd.io/bbolt"
)

// Record says why a message failed: by the same word as the Event, for a message on disk and a
// Secret one, and for each way to fail. Nothing of what the transport said is in it or on disk.
func TestRecordSaysWhyAMessageFailed(t *testing.T) {
	db, _ := openTestDB(t)
	clk := newTestClock(time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC))
	tr, rec := newFakeTransport(), &fakeRecorder{}
	m, err := New(db, defaultTestConfig(), nil, WithClock(clk.Now), WithTransport(SMS, tr), WithRecorder(rec))
	if err != nil {
		t.Fatal(err)
	}
	text := func(_ context.Context, s string) string { return s }
	plain := Declare(Spec[string]{Key: "test.reason", Channels: SMS, Text: text})
	secret := Declare(Spec[string]{Key: "test.reason_secret", Channels: SMS, Secret: true, Text: text})
	const said = "no such subscriber +201012345678"
	tr.SetFunc(func(_ context.Context, e Envelope) error {
		switch e.Text {
		case "dead":
			return Undeliverable(errors.New(said))
		case "refused":
			return Permanent(errors.New(said))
		case "sent":
			return nil
		}
		return errors.New(said)
	})
	ctx := t.Context()
	to := Recipient{Channel: SMS, Address: "+201012345678"}
	type want struct {
		state  State
		reason Reason
	}
	wants := map[ID]want{}
	send := func(msg Message, w want) ID {
		t.Helper()
		id, err := m.Send(ctx, to, msg)
		if err != nil {
			t.Fatal(err)
		}
		wants[id] = w
		return id
	}
	later := clk.Now().Add(100 * time.Hour)
	for _, k := range []*Kind[string]{plain, secret} {
		send(k.With("dead").NotAfter(later), want{Failed, ReasonUndeliverable})
		send(k.With("refused").NotAfter(later), want{Failed, ReasonPermanent})
		send(k.With("away").NotAfter(later), want{Failed, ReasonRetryLimit})
		send(k.With("sent").NotAfter(later), want{Sent, ""})
		send(k.With("late").NotAfter(clk.Now().Add(time.Second)), want{Expired, ""})
		if err := m.Cancel(ctx, send(k.With("back").NotAfter(later), want{Cancelled, ""})); err != nil {
			t.Fatal(err)
		}
	}
	spoilt := send(plain.With("spoilt"), want{Failed, ReasonCorrupt})
	if err := db.Update(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(defaultBucketName)).Bucket(bodiesBucket).Put([]byte(spoilt), []byte{0xff})
	}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := m.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Minute)
	}
	for id, w := range wants {
		r, err := m.Record(ctx, id)
		if err != nil || r.State != w.state || r.Reason != w.reason {
			t.Errorf("Record = %+v, %v; want %s, %q", r, err, w.state, w.reason)
		}
	}
	for _, e := range rec.Events() {
		if w := wants[e.ID]; Reason(e.Reason) != w.reason || e.State != w.state {
			t.Errorf("Event = %+v, want %s, %q", e, w.state, w.reason)
		}
	}
	for where, v := range stored(t, db) {
		if strings.Contains(v, "subscriber") || strings.Contains(v, to.Address) {
			t.Errorf("%s holds what the transport said, or the address: %q", where, v)
		}
	}

	// A message that used up its attempts in a crash fails before another is made.
	tr.SetFunc(nil)
	id := send(plain.With("crashed"), want{})
	if err := db.Update(func(tx *bbolt.Tx) error {
		rb := tx.Bucket([]byte(defaultBucketName)).Bucket(recordsBucket)
		r, err := decodeRecord([]byte(id), rb.Get([]byte(id)))
		if err != nil {
			return err
		}
		r.Attempts = 3
		return putRecord(rb, r)
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if r, err := m.Record(ctx, id); err != nil || r.State != Failed || r.Reason != ReasonRetryLimit {
		t.Errorf("Record after a crash at the last attempt = %+v, %v", r, err)
	}
}

// A record that a version without the field wrote, one with a reason that a later version
// declared, and one of a later version with fields beyond it are read, and the layout stays 1.
func TestReasonAcrossVersions(t *testing.T) {
	record := func(state State, reason string) []byte {
		raw, err := marshal.Marshal(&storepb.Record{Id: "id1", Kind: "k", Channel: storepb.Channel_CHANNEL_SMS, State: string(state), Attempts: 2, Reason: reason})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	for name, c := range map[string]struct {
		raw  []byte
		want Reason
	}{
		"an older version's":        {record(Failed, ""), ""},
		"this version's":            {record(Failed, ReasonUndeliverable), ReasonUndeliverable},
		"a word of a later version": {record(Failed, "moon_phase"), ""},
		"a field of a later one":    {append(record(Failed, ReasonPermanent), 0x7a, 1, 'x'), ReasonPermanent}, // field 15
		"one that didn't fail":      {record(Sent, ReasonPermanent), ""},
	} {
		r, err := decodeRecord([]byte("id1"), c.raw)
		if err != nil || r.Reason != c.want || r.Attempts != 2 {
			t.Errorf("%s: %+v, %v; want the reason %q", name, r, err, c.want)
		}
	}
	if outboxVersion != 1 {
		t.Errorf("the layout is %d: an older version refuses the file", outboxVersion)
	}
}

// stored is every value in the outbox's buckets, by its path.
func stored(t *testing.T, db *bbolt.DB) map[string]string {
	t.Helper()
	all := map[string]string{}
	err := db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(defaultBucketName))
		return root.ForEachBucket(func(name []byte) error {
			return root.Bucket(name).ForEach(func(k, v []byte) error {
				all[string(name)+"/"+string(k)] = string(v)
				return nil
			})
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return all
}
