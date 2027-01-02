package messages

import (
	"fmt"
	"time"

	"go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/epistemer/messages/internal/storepb"
)

// The outbox stores protobuf records (internal/storepb, ADR 0006). The rest
// of the package works on Record and storedBody; only this file and
// outboxupgrade.go know the stored form.

var (
	recordsBucket = []byte("records") // <id> -> storepb.Record
	bodiesBucket  = []byte("bodies")  // <id> -> storepb.Body, while queued
	metaBucket    = []byte("meta")    // "version" -> the layout version
)

// storedBody is a queued message's envelope and schedule: the value of
// bodies/<id>, and of a Secret message in memory.
type storedBody struct {
	Envelope     Envelope
	FirstDueAt   time.Time
	NextDueAt    time.Time
	NotAfter     time.Time
	ClaimedUntil time.Time
	// FirstAttemptAt is when the first attempt was claimed: the origin of
	// retry.max_age (A6). Zero until then, and for a body written before A6.
	FirstAttemptAt time.Time
}

var marshal = proto.MarshalOptions{Deterministic: true}

func encodeRecord(r Record) ([]byte, error) {
	return marshal.Marshal(&storepb.Record{
		Id:       string(r.ID),
		Kind:     r.Kind,
		Channel:  storepb.Channel(r.Channel),
		State:    string(r.State),
		Attempts: int64(r.Attempts),
		Created:  timestamp(r.Created),
		Updated:  timestamp(r.Updated),
		Subject:  r.Subject,
		Reason:   string(r.Reason),
	})
}

// decodeRecord decodes the value of records/<key>. protobuf accepts an
// empty value and much else no Messages wrote, so a record that doesn't fit
// its key is reported as undecodable too.
func decodeRecord(key, raw []byte) (Record, error) {
	var pb storepb.Record
	if err := proto.Unmarshal(raw, &pb); err != nil {
		return Record{}, fmt.Errorf("messages: outbox record %s: %w", key, err)
	}
	r := Record{
		ID:       ID(pb.GetId()),
		Kind:     pb.GetKind(),
		Channel:  Channel(pb.GetChannel()),
		State:    State(pb.GetState()),
		Attempts: int(pb.GetAttempts()),
		Created:  fromTimestamp(pb.GetCreated()),
		Updated:  fromTimestamp(pb.GetUpdated()),
		Subject:  pb.GetSubject(),
	}
	if r.State == Failed {
		r.Reason = knownReason(pb.GetReason())
	}
	if err := r.fits(key); err != nil {
		return Record{}, err
	}
	if err := checkSubject(r.Subject); err != nil {
		return Record{}, fmt.Errorf("messages: outbox record %s has an invalid subject tag", key)
	}
	return r, nil
}

// subjectOf is the tag in a stored record, also in one that decodeRecord refuses, or "".
func subjectOf(raw []byte) string {
	var pb storepb.Record
	if proto.Unmarshal(raw, &pb) != nil {
		return ""
	}
	return pb.GetSubject()
}

// knownReason is a stored reason, or "" for none and for one that a newer version of messages
// declared: to this one it isn't known.
func knownReason(s string) Reason {
	switch s {
	case ReasonUndeliverable, ReasonPermanent, ReasonRetryLimit, ReasonCorrupt:
		return Reason(s)
	}
	return ""
}

// fits reports whether r can be the record stored under key. The channel
// may be unknown: an unreadable body's record is stored as Failed with
// whatever was known (claimNext).
func (r Record) fits(key []byte) error {
	switch {
	case string(r.ID) != string(key):
		return fmt.Errorf("messages: outbox record %s holds the ID %q", key, r.ID)
	case r.Channel != 0 && !r.Channel.isSingle():
		return fmt.Errorf("messages: outbox record %s has the channel %d", key, int(r.Channel))
	}
	switch r.State {
	case Queued, Sent, Failed, Expired, Cancelled, Lost:
		return nil
	}
	return fmt.Errorf("messages: outbox record %s has the state %q", key, r.State)
}

func encodeBody(b storedBody) ([]byte, error) {
	e := b.Envelope
	env := &storepb.Envelope{
		Id:        string(e.ID),
		MessageId: e.MessageID,
		Kind:      e.Kind,
		To: &storepb.Recipient{
			Channel: storepb.Channel(e.To.Channel),
			Address: e.To.Address,
			Name:    e.To.Name,
			Locale:  e.To.Locale,
		},
		Subject:  e.Subject,
		Text:     e.Text,
		Html:     e.HTML,
		NotAfter: timestamp(e.NotAfter),
		Attempt:  int64(e.Attempt),
	}
	if e.From != (Sender{}) {
		env.From = &storepb.Sender{Address: e.From.Address, Name: e.From.Name}
	}
	if e.Data != nil {
		env.Data = &storepb.StringMap{Entries: e.Data}
	}
	return marshal.Marshal(&storepb.Body{
		Envelope:       env,
		FirstDueAt:     timestamp(b.FirstDueAt),
		NextDueAt:      timestamp(b.NextDueAt),
		NotAfter:       timestamp(b.NotAfter),
		ClaimedUntil:   timestamp(b.ClaimedUntil),
		FirstAttemptAt: timestamp(b.FirstAttemptAt),
	})
}

// decodeBody decodes the value of bodies/<key>, which must hold an envelope
// for that ID on a single channel.
func decodeBody(key, raw []byte) (storedBody, error) {
	var pb storepb.Body
	if err := proto.Unmarshal(raw, &pb); err != nil {
		return storedBody{}, fmt.Errorf("messages: outbox body %s: %w", key, err)
	}
	if pb.GetEnvelope() == nil {
		return storedBody{}, fmt.Errorf("messages: outbox body %s has no envelope", key)
	}
	pe := pb.GetEnvelope()
	e := Envelope{
		ID:        ID(pe.GetId()),
		MessageID: pe.GetMessageId(),
		Kind:      pe.GetKind(),
		From:      Sender{Address: pe.GetFrom().GetAddress(), Name: pe.GetFrom().GetName()},
		To: Recipient{
			Channel: Channel(pe.GetTo().GetChannel()),
			Address: pe.GetTo().GetAddress(),
			Name:    pe.GetTo().GetName(),
			Locale:  pe.GetTo().GetLocale(),
		},
		Subject:  pe.GetSubject(),
		Text:     pe.GetText(),
		HTML:     pe.GetHtml(),
		NotAfter: fromTimestamp(pe.GetNotAfter()),
		Attempt:  int(pe.GetAttempt()),
	}
	if d := pe.GetData(); d != nil {
		e.Data = d.GetEntries()
		if e.Data == nil {
			e.Data = map[string]string{}
		}
	}
	if ts := pb.GetFirstAttemptAt(); ts != nil && ts.CheckValid() != nil {
		return storedBody{}, fmt.Errorf("messages: outbox body %s has an invalid first_attempt_at", key)
	}
	b := storedBody{
		Envelope:       e,
		FirstDueAt:     fromTimestamp(pb.GetFirstDueAt()),
		NextDueAt:      fromTimestamp(pb.GetNextDueAt()),
		NotAfter:       fromTimestamp(pb.GetNotAfter()),
		ClaimedUntil:   fromTimestamp(pb.GetClaimedUntil()),
		FirstAttemptAt: fromTimestamp(pb.GetFirstAttemptAt()),
	}
	if err := b.fits(key); err != nil {
		return storedBody{}, err
	}
	return b, nil
}

// fits reports whether b can be the body stored under key.
func (b storedBody) fits(key []byte) error {
	switch {
	case string(b.Envelope.ID) != string(key):
		return fmt.Errorf("messages: outbox body %s holds the ID %q", key, b.Envelope.ID)
	case !b.Envelope.To.Channel.isSingle():
		return fmt.Errorf("messages: outbox body %s has the channel %d", key, int(b.Envelope.To.Channel))
	}
	return nil
}

// timestamp stores t. The zero time is stored as no timestamp at all, so it
// reads back as the zero time and not as 1970.
func timestamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// fromTimestamp reads what timestamp stored, in UTC.
func fromTimestamp(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

// putRecord encodes r and stores it in records.
func putRecord(rb *bbolt.Bucket, r Record) error {
	raw, err := encodeRecord(r)
	if err != nil {
		return err
	}
	return rb.Put([]byte(r.ID), raw)
}

// putBody encodes b and stores it in bodies.
func putBody(bb *bbolt.Bucket, b storedBody) error {
	raw, err := encodeBody(b)
	if err != nil {
		return err
	}
	return bb.Put([]byte(b.Envelope.ID), raw)
}
