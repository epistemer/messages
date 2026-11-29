package messages

import (
	"bytes"
	"context"
	"reflect"
	"testing"
	"time"

	"go.etcd.io/bbolt"
	"google.golang.org/protobuf/proto"

	"github.com/epistemer/messages/internal/storepb"
)

// utc returns t as the codec reads it back: in UTC, without a monotonic reading.
func utc(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Round(0)
}

func utcBody(b storedBody) storedBody {
	b.FirstDueAt, b.NextDueAt, b.NotAfter, b.ClaimedUntil = utc(b.FirstDueAt), utc(b.NextDueAt), utc(b.NotAfter), utc(b.ClaimedUntil)
	b.Envelope.NotAfter = utc(b.Envelope.NotAfter)
	return b
}

func TestCodecRoundTrip(t *testing.T) {
	cairo := time.FixedZone("EET", 2*60*60)
	created := time.Date(2026, 11, 29, 12, 0, 0, 123456789, cairo)
	farFuture := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	beforeEpoch := time.Date(1969, 7, 20, 20, 17, 40, 1, time.UTC)

	records := []Record{
		{ID: "r1", Kind: "k.email", Channel: Email, State: Queued, Created: created, Updated: created},
		{ID: "r2", Kind: "k.sms", Channel: SMS, State: Sent, Attempts: 3, Created: created, Updated: created.Add(time.Minute)},
		{ID: "r3", Kind: "k.push", Channel: Push, State: Expired, Created: beforeEpoch, Updated: farFuture},
		// What claimNext stores for a body it can't read whose record it can't read either.
		{ID: "r4", State: Failed, Updated: created},
	}
	for _, want := range records {
		raw, err := encodeRecord(want)
		if err != nil {
			t.Fatalf("encodeRecord(%s): %v", want.ID, err)
		}
		got, err := decodeRecord([]byte(want.ID), raw)
		if err != nil {
			t.Fatalf("decodeRecord(%s): %v", want.ID, err)
		}
		want.Created, want.Updated = utc(want.Created), utc(want.Updated)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("record round trip:\n got %+v\nwant %+v", got, want)
		}
	}

	bodies := map[string]storedBody{
		"email, never tried": {
			Envelope: Envelope{
				ID: "b1", MessageID: "<b1@confab.example>", Kind: "k.email",
				From:    Sender{Address: "noreply@confab.example", Name: "Confab"},
				To:      Recipient{Channel: Email, Address: "ana@confab.example", Name: "Ana", Locale: "ar"},
				Subject: "Subject", Text: "Text", HTML: "<p>HTML</p>",
			},
			FirstDueAt: created, NextDueAt: created,
		},
		"sms, claimed, with a deadline": {
			Envelope: Envelope{
				ID: "b2", Kind: "k.sms",
				To:       Recipient{Channel: SMS, Address: "+201012345678"},
				Text:     "Text",
				NotAfter: created.Add(time.Hour),
				Attempt:  2,
			},
			FirstDueAt: created, NextDueAt: created.Add(1500 * time.Millisecond),
			NotAfter: created.Add(time.Hour), ClaimedUntil: created.Add(30 * time.Second),
		},
		"push with data and a far deadline": {
			Envelope: Envelope{
				ID: "b3", Kind: "k.push",
				To:      Recipient{Channel: Push, Address: `{"endpoint":"https://push.example/x"}`},
				Subject: "Title", Text: "Body",
				Data:     map[string]string{"room": "Hall B", "talk_id": "42"},
				NotAfter: farFuture,
			},
			FirstDueAt: created, NextDueAt: created, NotAfter: farFuture,
		},
		"push with an empty map": {
			Envelope: Envelope{
				ID: "b4", Kind: "k.push",
				To:   Recipient{Channel: Push, Address: "token"},
				Data: map[string]string{},
			},
			FirstDueAt: created, NextDueAt: created,
		},
		"push without data": {
			Envelope: Envelope{
				ID: "b5", Kind: "k.push",
				To: Recipient{Channel: Push, Address: "token"},
			},
			FirstDueAt: created, NextDueAt: created,
		},
	}
	for name, want := range bodies {
		raw, err := encodeBody(want)
		if err != nil {
			t.Fatalf("%s: encodeBody: %v", name, err)
		}
		got, err := decodeBody([]byte(want.Envelope.ID), raw)
		if err != nil {
			t.Fatalf("%s: decodeBody: %v", name, err)
		}
		if want := utcBody(want); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: body round trip:\n got %+v\nwant %+v", name, got, want)
		}
		// A nil map and an empty one reach transports differently (webpush's "data": null or {}).
		if (got.Envelope.Data == nil) != (want.Envelope.Data == nil) {
			t.Errorf("%s: Data nil = %v, want %v", name, got.Envelope.Data == nil, want.Envelope.Data == nil)
		}
		if got.NotAfter.IsZero() != want.NotAfter.IsZero() || got.ClaimedUntil.IsZero() != want.ClaimedUntil.IsZero() {
			t.Errorf("%s: a zero time didn't stay zero: NotAfter %v, ClaimedUntil %v", name, got.NotAfter, got.ClaimedUntil)
		}
	}
}

func TestEncodeIsDeterministic(t *testing.T) {
	b := storedBody{
		Envelope: Envelope{
			ID: "b1", Kind: "k.push", To: Recipient{Channel: Push, Address: "token"},
			Data: map[string]string{"a": "1", "b": "2", "c": "3", "d": "4", "e": "5", "f": "6"},
		},
	}
	first, err := encodeBody(b)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		again, err := encodeBody(b)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, again) {
			t.Fatalf("encodeBody wrote different bytes for the same body")
		}
	}
}

func TestDecodeRefusesWhatDoesNotFit(t *testing.T) {
	enc := func(m proto.Message) []byte {
		t.Helper()
		raw, err := proto.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	key := []byte("id1")
	records := map[string][]byte{
		"not protobuf":        {0xff},
		"empty":               {},
		"JSON from v0.2":      []byte(`{"ID":"id1","Kind":"k","Channel":1,"State":"queued"}`),
		"another ID":          enc(&storepb.Record{Id: "id2", Channel: storepb.Channel_CHANNEL_EMAIL, State: "queued"}),
		"two channels":        enc(&storepb.Record{Id: "id1", Channel: storepb.Channel(Email | SMS), State: "queued"}),
		"an unknown state":    enc(&storepb.Record{Id: "id1", Channel: storepb.Channel_CHANNEL_EMAIL, State: "held"}),
		"no state":            enc(&storepb.Record{Id: "id1", Channel: storepb.Channel_CHANNEL_EMAIL}),
		"field of wrong type": {0x0a, 0x03, 'i', 'd', '1', 0x22, 0x01}, // state truncated
	}
	for name, raw := range records {
		if r, err := decodeRecord(key, raw); err == nil {
			t.Errorf("decodeRecord(%s) = %+v, want an error", name, r)
		}
	}
	bodies := map[string][]byte{
		"not protobuf":   {0xff},
		"empty":          {},
		"no envelope":    {0x08, 0x01},
		"JSON from v0.2": []byte(`{"envelope":{"ID":"id1","To":{"Channel":1}}}`),
		"another ID":     enc(&storepb.Body{Envelope: &storepb.Envelope{Id: "id2", To: &storepb.Recipient{Channel: storepb.Channel_CHANNEL_SMS}}}),
		"no recipient":   enc(&storepb.Body{Envelope: &storepb.Envelope{Id: "id1"}}),
		"no channel":     enc(&storepb.Body{Envelope: &storepb.Envelope{Id: "id1", To: &storepb.Recipient{Address: "x"}}}),
	}
	for name, raw := range bodies {
		if b, err := decodeBody(key, raw); err == nil {
			t.Errorf("decodeBody(%s) = %+v, want an error", name, b)
		}
	}
}

// FuzzDecode checks that no stored value, however broken, panics the
// codec: claimNext decodes inside the claim transaction, and a panic there
// would stop Run's worker.
func FuzzDecode(f *testing.F) {
	rec, _ := encodeRecord(Record{ID: "id1", Kind: "k", Channel: Email, State: Queued, Created: time.Unix(1, 2)})
	body, _ := encodeBody(storedBody{Envelope: Envelope{ID: "id1", To: Recipient{Channel: Push}, Data: map[string]string{"a": "b"}}, NotAfter: time.Unix(3, 4)})
	for _, seed := range [][]byte{rec, body, {}, {0xff}, {0x08, 0x01}, []byte(`{"ID":"id1"}`)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		_, _ = decodeRecord([]byte("id1"), raw)
		_, _ = decodeBody([]byte("id1"), raw)
	})
}

// TestOutboxStoresProtobuf reads the bytes Send leaves in bbolt: a version
// in meta, and protobuf records, not JSON (ADR 0006).
func TestOutboxStoresProtobuf(t *testing.T) {
	db, _ := openTestDB(t)
	t0 := time.Date(2026, 11, 29, 12, 0, 0, 5, time.UTC)
	m, err := New(db, defaultTestConfig(), nil, WithClock(newTestClock(t0).Now), WithTransport(Email, newFakeTransport()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	kind := Declare(Spec[string]{
		Key:      "test.protobuf",
		Channels: Email,
		Subject:  func(_ context.Context, s string) string { return "Subject " + s },
		Text:     func(_ context.Context, s string) string { return "Text " + s },
	})
	id, err := m.Send(context.Background(), Recipient{Channel: Email, Address: "ana@confab.example", Locale: "ar"}, kind.With("x"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	err = db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(defaultBucketName))
		if v := root.Bucket(metaBucket).Get(versionKey); !bytes.Equal(v, []byte{outboxVersion}) {
			t.Errorf("meta/version = %x, want %x", v, []byte{outboxVersion})
		}
		rawRec := root.Bucket(recordsBucket).Get([]byte(id))
		rawBody := root.Bucket(bodiesBucket).Get([]byte(id))
		for name, raw := range map[string][]byte{"record": rawRec, "body": rawBody} {
			if len(raw) == 0 || raw[0] == '{' {
				t.Errorf("%s = %q, want protobuf", name, raw)
			}
		}
		var pr storepb.Record
		if err := proto.Unmarshal(rawRec, &pr); err != nil {
			t.Fatalf("records/%s isn't a storepb.Record: %v", id, err)
		}
		if pr.GetId() != string(id) || pr.GetKind() != "test.protobuf" || pr.GetChannel() != storepb.Channel_CHANNEL_EMAIL ||
			pr.GetState() != "queued" || !pr.GetCreated().AsTime().Equal(t0) {
			t.Errorf("records/%s = %v", id, &pr)
		}
		var pb storepb.Body
		if err := proto.Unmarshal(rawBody, &pb); err != nil {
			t.Fatalf("bodies/%s isn't a storepb.Body: %v", id, err)
		}
		e := pb.GetEnvelope()
		if e.GetId() != string(id) || e.GetSubject() != "Subject x" || e.GetTo().GetAddress() != "ana@confab.example" ||
			e.GetTo().GetLocale() != "ar" || e.GetFrom().GetName() != "Confab" || pb.GetNotAfter() != nil || pb.GetClaimedUntil() != nil {
			t.Errorf("bodies/%s = %v", id, &pb)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
