package messages

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestNilTranslatorRendersEnglishDefaults(t *testing.T) {
	db, _ := openTestDB(t)
	tr := newFakeTransport()
	m, err := New(db, defaultTestConfig(), nil, WithTransport(Email, tr))
	if err != nil {
		t.Fatalf("New with a nil translator: %v", err)
	}
	kind := Declare(Spec[string]{
		Key:      "test.nil_translator",
		Channels: Email,
		Subject:  func(ctx context.Context, s string) string { return testL10nSubject.T(ctx, s) },
		Text:     func(ctx context.Context, s string) string { return testL10nText.T(ctx, s, "123") },
	})
	if _, err := m.Send(context.Background(), Recipient{Channel: Email, Address: "a@example.com", Locale: "ar"}, kind.With("Sara")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if err := m.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	got := tr.Sent()
	if len(got) != 1 || got[0].Subject != "Hello Sara" || got[0].Text != "Welcome Sara, your code is 123." {
		t.Errorf("envelopes = %+v", got)
	}
}

type outboxCfg string

func (c outboxCfg) MessagesOutbox() string { return string(c) }

func TestOpenOutbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	db, err := OpenOutbox(outboxCfg(path))
	if err != nil {
		t.Fatalf("OpenOutbox: %v", err)
	}
	if _, err := New(db, defaultTestConfig(), nil); err != nil {
		t.Errorf("New on the opened file: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 && os.PathSeparator == '/' {
		t.Errorf("file: %v, %v", fi, err)
	}
	if _, err := OpenOutbox(outboxCfg(filepath.Join(t.TempDir(), "missing-dir", "x.db"))); err == nil {
		t.Error("OpenOutbox into a missing directory succeeded")
	}
}
