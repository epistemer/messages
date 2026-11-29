package messages

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

// v020Fixture is testdata/outbox-v0.2.0.json: the raw values messages
// v0.2.0 stored, one message in each state (testdata/outboxv020 writes it).
type v020Fixture struct {
	Clock   string            `json:"clock"`
	Cases   map[string]string `json:"cases"`
	Records map[string]string `json:"records"`
	Bodies  map[string]string `json:"bodies"`
}

func loadV020(t *testing.T) v020Fixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/outbox-v0.2.0.json")
	if err != nil {
		t.Fatal(err)
	}
	var f v020Fixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// writeV020 lays the fixture out as v0.2.0 left it: the buckets and their
// JSON values, and no meta bucket.
func writeV020(t *testing.T, db *bbolt.DB, f v020Fixture) {
	t.Helper()
	err := db.Update(func(tx *bbolt.Tx) error {
		root, err := tx.CreateBucket([]byte(defaultBucketName))
		if err != nil {
			return err
		}
		for name, values := range map[string]map[string]string{"records": f.Records, "bodies": f.Bodies} {
			b, err := root.CreateBucket([]byte(name))
			if err != nil {
				return err
			}
			for k, v := range values {
				if err := b.Put([]byte(k), []byte(v)); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// dump returns every key and value under the top bucket, nested buckets
// included, so a test can tell whether a file changed.
func dump(t *testing.T, db *bbolt.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	var walk func(prefix string, b *bbolt.Bucket) error
	walk = func(prefix string, b *bbolt.Bucket) error {
		return b.ForEach(func(k, v []byte) error {
			if v == nil {
				out[prefix+string(k)+"/"] = ""
				return walk(prefix+string(k)+"/", b.Bucket(k))
			}
			out[prefix+string(k)] = string(v)
			return nil
		})
	}
	err := db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(defaultBucketName))
		if root == nil {
			return nil
		}
		return walk("", root)
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestUpgradeV020Outbox opens an outbox that messages v0.2.0 wrote and
// checks that every message keeps its state, and that the queued ones are
// delivered as v0.2.0 would have delivered them: leases, backoff and
// schedules kept, and attempts counted on.
func TestUpgradeV020Outbox(t *testing.T) {
	f := loadV020(t)
	at, err := time.Parse(time.RFC3339Nano, f.Clock)
	if err != nil {
		t.Fatal(err)
	}
	db, _ := openTestDB(t)
	writeV020(t, db, f)

	clk := newTestClock(at)
	cfg := defaultTestConfig()
	cfg.retryAttempts = 5
	cfg.domain = ""
	email, sms, push := newFakeTransport(), newFakeTransport(), newFakeTransport()
	m, err := New(db, cfg, nil,
		WithClock(clk.Now),
		WithTransport(Email, email),
		WithTransport(SMS, sms),
		WithTransport(Push, push),
	)
	if err != nil {
		t.Fatalf("New on a v0.2.0 outbox: %v", err)
	}

	// Every value is protobuf now, and the layout has its version.
	err = db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte(defaultBucketName))
		if v := root.Bucket(metaBucket).Get(versionKey); !bytes.Equal(v, []byte{outboxVersion}) {
			t.Errorf("meta/version = %x after the upgrade", v)
		}
		if n := root.Bucket(recordsBucket).Stats().KeyN; n != len(f.Records) {
			t.Errorf("%d records after the upgrade, want %d", n, len(f.Records))
		}
		if n := root.Bucket(bodiesBucket).Stats().KeyN; n != len(f.Bodies) {
			t.Errorf("%d bodies after the upgrade, want %d", n, len(f.Bodies))
		}
		if err := root.Bucket(recordsBucket).ForEach(func(k, v []byte) error {
			_, err := decodeRecord(k, v)
			return err
		}); err != nil {
			t.Errorf("records: %v", err)
		}
		return root.Bucket(bodiesBucket).ForEach(func(k, v []byte) error {
			_, err := decodeBody(k, v)
			return err
		})
	})
	if err != nil {
		t.Fatalf("bodies: %v", err)
	}

	id := func(name string) ID { return ID(f.Cases[name]) }
	created := time.Date(2026, 11, 29, 10, 0, 0, 123456789, time.UTC) // 12:00 at +02:00
	later := created.Add(2 * time.Minute)
	wantRecords := map[string]Record{
		"sent":            {Kind: "fixture.email", Channel: Email, State: Sent, Attempts: 1, Created: created, Updated: created},
		"failed":          {Kind: "fixture.sms", Channel: SMS, State: Failed, Attempts: 1, Created: created, Updated: created},
		"cancelled":       {Kind: "fixture.email", Channel: Email, State: Cancelled, Created: created, Updated: created},
		"expired":         {Kind: "fixture.push_plain", Channel: Push, State: Expired, Created: created, Updated: later},
		"backed_off":      {Kind: "fixture.sms", Channel: SMS, State: Queued, Attempts: 1, Created: later, Updated: later},
		"in_flight":       {Kind: "fixture.email", Channel: Email, State: Queued, Attempts: 1, Created: later, Updated: later},
		"queued":          {Kind: "fixture.email", Channel: Email, State: Queued, Created: later, Updated: later},
		"scheduled":       {Kind: "fixture.sms", Channel: SMS, State: Queued, Created: later, Updated: later},
		"push_data":       {Kind: "fixture.push_data", Channel: Push, State: Queued, Created: later, Updated: later},
		"push_empty_data": {Kind: "fixture.push_data", Channel: Push, State: Queued, Created: later, Updated: later},
		"push_nil_data":   {Kind: "fixture.push_plain", Channel: Push, State: Queued, Created: later, Updated: later},
	}
	if len(wantRecords) != len(f.Cases) {
		t.Fatalf("the fixture has %d cases, the test knows %d", len(f.Cases), len(wantRecords))
	}
	for name, want := range wantRecords {
		want.ID = id(name)
		got, err := m.Record(context.Background(), want.ID)
		if err != nil {
			t.Fatalf("Record(%s): %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Record(%s):\n got %+v\nwant %+v", name, got, want)
		}
		if stored, queued := hasStoredBody(t, db, defaultBucketName, want.ID), want.State == Queued; stored != queued {
			t.Errorf("%s: a body is stored = %v, want %v", name, stored, queued)
		}
	}

	// At the fixture's clock the never-tried messages are due. The claimed
	// one's lease (until 12:02:30) and the backed-off one's retry (12:02:00.78)
	// are still ahead, and the scheduled one waits for 13:02.
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	byID := func(envs ...[]Envelope) map[ID]Envelope {
		out := map[ID]Envelope{}
		for _, list := range envs {
			for _, e := range list {
				out[e.ID] = e
			}
		}
		return out
	}
	got := byID(email.Sent(), sms.Sent(), push.Sent())
	if len(got) != 4 {
		t.Fatalf("first Flush delivered %d messages, want the 4 never tried: %v", len(got), got)
	}
	device := `{"endpoint":"https://push.example/x","keys":{"p256dh":"k","auth":"a"}}`
	farFuture := time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)
	wantEnvelopes := map[string]Envelope{
		"queued": {
			MessageID: "<" + string(id("queued")) + "@confab.example>", Kind: "fixture.email",
			From:    Sender{Address: "noreply@confab.example", Name: "Confab"},
			To:      Recipient{Channel: Email, Address: "ana@confab.example", Name: "Ana", Locale: "ar"},
			Subject: "Subject queued", Text: "Text queued", HTML: "<p>HTML queued</p>", Attempt: 1,
		},
		"push_data": {
			Kind: "fixture.push_data", To: Recipient{Channel: Push, Address: device},
			Subject: "Title", Text: "Body", Data: map[string]string{"room": "Hall B", "talk_id": "42"},
			NotAfter: farFuture, Attempt: 1,
		},
		"push_empty_data": {
			Kind: "fixture.push_data", To: Recipient{Channel: Push, Address: device},
			Subject: "Title", Text: "Body", Data: map[string]string{}, Attempt: 1,
		},
		"push_nil_data": {
			Kind: "fixture.push_plain", To: Recipient{Channel: Push, Address: device},
			Subject: "Title nil", Text: "Body nil", Attempt: 1,
		},
	}
	check := func(name string, want Envelope) {
		t.Helper()
		want.ID = id(name)
		e, ok := got[want.ID]
		if !ok {
			t.Errorf("%s was not delivered", name)
			return
		}
		if !reflect.DeepEqual(e, want) {
			t.Errorf("%s delivered as\n %+v\nwant %+v", name, e, want)
		}
	}
	for name, want := range wantEnvelopes {
		check(name, want)
	}

	// After the lease and the backoff: the claimed and the backed-off
	// messages, each on its second attempt.
	clk.Advance(time.Minute)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	got = byID(email.Sent(), sms.Sent(), push.Sent())
	if len(got) != 6 {
		t.Fatalf("second Flush: %d delivered in all, want 6", len(got))
	}
	check("in_flight", Envelope{
		MessageID: "<" + string(id("in_flight")) + "@confab.example>", Kind: "fixture.email",
		From:    Sender{Address: "noreply@confab.example", Name: "Confab"},
		To:      Recipient{Channel: Email, Address: "ana@confab.example", Name: "Ana", Locale: "ar"},
		Subject: "Subject in_flight", Text: "Text in_flight", HTML: "<p>HTML in_flight</p>", Attempt: 2,
	})
	check("backed_off", Envelope{
		Kind: "fixture.sms", To: Recipient{Channel: SMS, Address: "+201012345678", Locale: "en"},
		Text: "SMS backed_off", Attempt: 2,
	})

	// The scheduled message, once its NotBefore has passed.
	clk.Advance(time.Hour)
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	got = byID(email.Sent(), sms.Sent(), push.Sent())
	check("scheduled", Envelope{
		Kind: "fixture.sms", To: Recipient{Channel: SMS, Address: "+201012345678", Locale: "en"},
		Text: "SMS scheduled", NotAfter: later.Add(2 * time.Hour), Attempt: 1,
	})
	if len(got) != 7 {
		t.Fatalf("%d delivered in all, want the 7 queued", len(got))
	}
	for name := range wantEnvelopes {
		if r, err := m.Record(context.Background(), id(name)); err != nil || r.State != Sent {
			t.Errorf("Record(%s) = %+v, %v; want Sent", name, r, err)
		}
	}
}

// TestUpgradeRunsOnce opens an upgraded outbox again and checks that
// nothing changes.
func TestUpgradeRunsOnce(t *testing.T) {
	db, _ := openTestDB(t)
	writeV020(t, db, loadV020(t))
	if _, err := New(db, defaultTestConfig(), nil); err != nil {
		t.Fatalf("New: %v", err)
	}
	upgraded := dump(t, db)
	if _, err := New(db, defaultTestConfig(), nil); err != nil {
		t.Fatalf("New again: %v", err)
	}
	if again := dump(t, db); !reflect.DeepEqual(again, upgraded) {
		t.Fatalf("opening an upgraded outbox changed it")
	}
}

// TestUpgradeRefusesWhatItCannotRead checks that a value that isn't v0.2.0
// JSON fails New with an error naming it, and leaves the whole file as it
// was.
func TestUpgradeRefusesWhatItCannotRead(t *testing.T) {
	f := loadV020(t)
	queued := f.Cases["queued"]
	for name, spoil := range map[string]func(f *v020Fixture){
		"a body that isn't JSON": func(f *v020Fixture) { f.Bodies[queued] = "{not json" },
		"a record that isn't JSON": func(f *v020Fixture) {
			f.Records[queued] = string([]byte{0x0a, 0x02, 'i', 'd'})
		},
		"a record for another ID": func(f *v020Fixture) {
			f.Records[queued] = strings.Replace(f.Records[queued], queued, "0123456789abcdef0123456789abcdef", 1)
		},
		"a body without an envelope": func(f *v020Fixture) { f.Bodies[queued] = `{"first_due_at":"2026-11-29T12:02:00Z"}` },
	} {
		t.Run(name, func(t *testing.T) {
			f := loadV020(t)
			spoil(&f)
			db, _ := openTestDB(t)
			writeV020(t, db, f)
			before := dump(t, db)

			_, err := New(db, defaultTestConfig(), nil)
			if err == nil {
				t.Fatalf("New upgraded an outbox with %s", name)
			}
			for _, want := range []string{queued, "move the file aside"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("New's error %q doesn't say %q", err, want)
				}
			}
			if after := dump(t, db); !reflect.DeepEqual(after, before) {
				t.Errorf("a refused upgrade changed the file")
			}
		})
	}
}

// TestNewRefusesOtherLayouts checks that New won't read an outbox a newer
// layout wrote, or a version it never wrote.
func TestNewRefusesOtherLayouts(t *testing.T) {
	for name, version := range map[string][]byte{
		"newer":   {outboxVersion + 1},
		"unknown": {0},
		"long":    {outboxVersion, 0},
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := openTestDB(t)
			err := db.Update(func(tx *bbolt.Tx) error {
				root, err := tx.CreateBucket([]byte(defaultBucketName))
				if err != nil {
					return err
				}
				meta, err := root.CreateBucket(metaBucket)
				if err != nil {
					return err
				}
				return meta.Put(versionKey, version)
			})
			if err != nil {
				t.Fatal(err)
			}
			_, err = New(db, defaultTestConfig(), nil)
			if err == nil || !strings.Contains(err.Error(), "layout version") {
				t.Fatalf("New = %v, want a layout version error", err)
			}
			if name == "newer" && !strings.Contains(err.Error(), "newer version of messages") {
				t.Errorf("New's error %q doesn't name a newer version", err)
			}
		})
	}
}

// TestNewOnEmptyV020Buckets: v0.2.0 created the buckets but stored nothing.
func TestNewOnEmptyV020Buckets(t *testing.T) {
	db, _ := openTestDB(t)
	writeV020(t, db, v020Fixture{})
	if _, err := New(db, defaultTestConfig(), nil); err != nil {
		t.Fatalf("New: %v", err)
	}
	if v := dump(t, db)["meta/version"]; v != string([]byte{outboxVersion}) {
		t.Fatalf("meta/version = %x", v)
	}
}

// TestCompactKeepsLayout checks that a compacted copy carries the layout
// version, so New opens it without trying to upgrade it.
func TestCompactKeepsLayout(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newFakeTransport()
	m, err := New(db, defaultTestConfig(), nil, WithTransport(SMS, tr))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	kind := Declare(Spec[string]{
		Key:      "test.compact_layout",
		Channels: SMS,
		Text:     func(_ context.Context, s string) string { return s },
	})
	id, err := m.Send(context.Background(), Recipient{Channel: SMS, Address: "+201012345678"}, kind.With("hi"))
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	dst, _ := openTestDB(t)
	if err := m.Compact(dst); err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if v := dump(t, dst)["meta/version"]; v != string([]byte{outboxVersion}) {
		t.Fatalf("meta/version in the copy = %x", v)
	}
	m2, err := New(dst, defaultTestConfig(), nil, WithTransport(SMS, tr))
	if err != nil {
		t.Fatalf("New on the copy: %v", err)
	}
	if r, err := m2.Record(context.Background(), id); err != nil || r.State != Queued {
		t.Fatalf("Record in the copy = %+v, %v", r, err)
	}
	if err := m2.Flush(context.Background()); err != nil {
		t.Fatalf("Flush the copy: %v", err)
	}
	if sent := tr.Sent(); len(sent) != 1 || sent[0].ID != id || sent[0].Text != "hi" {
		t.Fatalf("the copy delivered %+v", sent)
	}
}
