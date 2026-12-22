package dir_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/i18n"
	"github.com/epistemer/i18n/i18ntest"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/dir"
	"github.com/epistemer/messages/internal/testtext"
	"go.etcd.io/bbolt"
)

type dirCfg struct {
	path string
}

func (c dirCfg) MessagesDirPath() string { return c.path }

func TestNewValidationAndWarning(t *testing.T) {
	if _, err := dir.New(nil); err == nil {
		t.Fatal("New(nil) succeeded, want error")
	}
	if _, err := dir.New(dirCfg{path: ""}); err == nil {
		t.Fatal("New(empty path) succeeded, want error")
	}
	if _, err := dir.New(dirCfg{path: "   "}); err == nil {
		t.Fatal("New(whitespace path) succeeded, want error")
	}

	var buf bytes.Buffer
	var records []slog.Record
	handler := &recordingHandler{
		inner:   slog.NewTextHandler(&buf, nil),
		records: &records,
	}
	outDir := filepath.Join(t.TempDir(), "dev-outbox")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(slog.New(handler)))
	if err != nil {
		t.Fatalf("New(%q): %v", outDir, err)
	}
	if tr == nil {
		t.Fatal("New returned nil Transport")
	}
	if len(records) != 1 {
		t.Fatalf("logged %d records, want 1", len(records))
	}
	if records[0].Level != slog.LevelWarn {
		t.Errorf("log level = %v, want %v", records[0].Level, slog.LevelWarn)
	}
	if !strings.Contains(buf.String(), outDir) {
		t.Errorf("warning log %q does not name directory %q", buf.String(), outDir)
	}
}

type recordingHandler struct {
	inner   slog.Handler
	records *[]slog.Record
}

func (h *recordingHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *recordingHandler) Handle(ctx context.Context, r slog.Record) error {
	*h.records = append(*h.records, r)
	return h.inner.Handle(ctx, r)
}

func (h *recordingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &recordingHandler{inner: h.inner.WithAttrs(attrs), records: h.records}
}

func (h *recordingHandler) WithGroup(name string) slog.Handler {
	return &recordingHandler{inner: h.inner.WithGroup(name), records: h.records}
}

func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestDeliverEmailSMSPushContentsAndModes(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "maildir")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatalf("dir.New: %v", err)
	}

	const (
		emailID = messages.ID("0123456789abcdef0123456789abcdef")
		smsID   = messages.ID("fedcba9876543210fedcba9876543210")
		pushID  = messages.ID("aaaaaaaaaaaaaaaa0000000000000000")
	)

	// 1. Email (.eml)
	emailEnv := messages.Envelope{
		ID:        emailID,
		MessageID: "<0123456789abcdef0123456789abcdef@confab.example>",
		Kind:      "auth.sign_in_code",
		From:      messages.Sender{Name: "Confab", Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: "Layla", Address: "layla@example.com"},
		Subject:   "Your sign-in code",
		Text:      "Your sign-in code is 842913.\n",
	}
	if err := tr.Deliver(context.Background(), emailEnv); err != nil {
		t.Fatalf("Deliver(Email): %v", err)
	}

	// 2. SMS (.txt) — strictly Text only, no "To:" header line
	smsEnv := messages.Envelope{
		ID:   smsID,
		Kind: "auth.sign_in_code",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201001234567"},
		Text: "Confab sign-in code: 842913",
	}
	if err := tr.Deliver(context.Background(), smsEnv); err != nil {
		t.Fatalf("Deliver(SMS): %v", err)
	}

	// 3. Push (.json)
	deadline := time.Date(2026, 11, 29, 21, 0, 0, 0, time.UTC)
	pushEnv := messages.Envelope{
		ID:       pushID,
		Kind:     "confab.schedule_change",
		To:       messages.Recipient{Channel: messages.Push, Address: "https://push.example/sub/123"},
		Subject:  "Room change",
		Text:     "Talk moved to Hall B",
		Data:     map[string]string{"room": "Hall B", "talk_id": "42"},
		NotAfter: deadline,
	}
	if err := tr.Deliver(context.Background(), pushEnv); err != nil {
		t.Fatalf("Deliver(Push): %v", err)
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(outDir)
		if err != nil {
			t.Fatalf("Stat(%q): %v", outDir, err)
		}
		if got := dirInfo.Mode().Perm(); got != 0o700 {
			t.Errorf("dir perm = %04o, want 0700", got)
		}
	}

	// Check Email file
	emlPath := filepath.Join(outDir, string(emailID)+".eml")
	checkFileMode0600(t, emlPath)
	emlBytes, err := os.ReadFile(emlPath)
	if err != nil {
		t.Fatalf("ReadFile(.eml): %v", err)
	}
	parsedMsg, err := mail.ReadMessage(bytes.NewReader(emlBytes))
	if err != nil {
		t.Fatalf("mail.ReadMessage: %v", err)
	}
	if got := parsedMsg.Header.Get("Message-ID"); got != emailEnv.MessageID {
		t.Errorf("Message-ID = %q, want %q", got, emailEnv.MessageID)
	}
	if got := parsedMsg.Header.Get("Subject"); got != emailEnv.Subject {
		t.Errorf("Subject = %q, want %q", got, emailEnv.Subject)
	}
	qpBody, err := io.ReadAll(quotedprintable.NewReader(parsedMsg.Body))
	if err != nil {
		t.Fatalf("read qp body: %v", err)
	}
	if got := strings.ReplaceAll(string(qpBody), "\r\n", "\n"); got != emailEnv.Text {
		t.Errorf("email body = %q, want %q", got, emailEnv.Text)
	}

	// Check SMS file — must equal Text byte-for-byte with nothing else
	txtPath := filepath.Join(outDir, string(smsID)+".txt")
	checkFileMode0600(t, txtPath)
	txtBytes, err := os.ReadFile(txtPath)
	if err != nil {
		t.Fatalf("ReadFile(.txt): %v", err)
	}
	if string(txtBytes) != smsEnv.Text {
		t.Errorf("SMS .txt = %q, want exact Text %q", string(txtBytes), smsEnv.Text)
	}
	if strings.Contains(string(txtBytes), "To:") || strings.Contains(string(txtBytes), smsEnv.To.Address) {
		t.Errorf("SMS .txt must not contain To header or address: %q", string(txtBytes))
	}

	// Check Push file — {id, kind, to, subject, text, data, not_after}
	jsonPath := filepath.Join(outDir, string(pushID)+".json")
	checkFileMode0600(t, jsonPath)
	jsonBytes, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("ReadFile(.json): %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(jsonBytes, &rawMap); err != nil {
		t.Fatalf("Unmarshal push JSON map: %v", err)
	}
	wantKeys := []string{"id", "kind", "to", "subject", "text", "data", "not_after"}
	if len(rawMap) != len(wantKeys) {
		t.Errorf("push JSON has %d keys (%v), want %d (%v)", len(rawMap), rawMap, len(wantKeys), wantKeys)
	}
	for _, k := range wantKeys {
		if _, ok := rawMap[k]; !ok {
			t.Errorf("push JSON missing key %q", k)
		}
	}
	var gotPush struct {
		ID       messages.ID       `json:"id"`
		Kind     string            `json:"kind"`
		To       string            `json:"to"`
		Subject  string            `json:"subject"`
		Text     string            `json:"text"`
		Data     map[string]string `json:"data"`
		NotAfter time.Time         `json:"not_after"`
	}
	if err := json.Unmarshal(jsonBytes, &gotPush); err != nil {
		t.Fatalf("Unmarshal push JSON struct: %v", err)
	}
	if gotPush.ID != pushID || gotPush.Kind != pushEnv.Kind || gotPush.To != pushEnv.To.Address ||
		gotPush.Subject != pushEnv.Subject || gotPush.Text != pushEnv.Text ||
		gotPush.Data["room"] != "Hall B" || gotPush.Data["talk_id"] != "42" ||
		!gotPush.NotAfter.Equal(deadline) {
		t.Errorf("unexpected push JSON content: %+v", gotPush)
	}
}

func checkFileMode0600(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q): %v", path, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("%s mode = %04o, want 0600", filepath.Base(path), got)
	}
}

func TestArabicSubjectAndMultipartRoundTrip(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "arabic-outbox")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatalf("dir.New: %v", err)
	}

	var (
		id            = messages.ID("abcdef0123456789abcdef0123456789")
		arabicSubject = testtext.Arabic("sign-in code for the confab conference")
		fromName      = testtext.Arabic("confab conference")
		toName        = testtext.Arabic("dr. layla hassan")
		textBody      = testtext.Arabic("hello dr. layla, your code is") + " 842913.\n"
		htmlBody      = "<!doctype html><html lang=\"ar\" dir=\"rtl\"><body dir=\"rtl\"><p>" + testtext.Arabic("hello dr. layla") + "</p><div dir=\"ltr\">842913</div></body></html>"
	)

	env := messages.Envelope{
		ID:        id,
		MessageID: "<abcdef0123456789abcdef0123456789@confab.example>",
		Kind:      "auth.sign_in_code",
		From:      messages.Sender{Name: fromName, Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: toName, Address: "layla@example.com", Locale: "ar"},
		Subject:   arabicSubject,
		Text:      textBody,
		HTML:      htmlBody,
	}
	if err := tr.Deliver(context.Background(), env); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(outDir, string(id)+".eml"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage: %v", err)
	}
	dec := new(mime.WordDecoder)
	decodedSubject, err := dec.DecodeHeader(msg.Header.Get("Subject"))
	if err != nil {
		t.Fatalf("DecodeHeader(Subject): %v", err)
	}
	if decodedSubject != arabicSubject {
		t.Errorf("decoded Subject = %q, want %q", decodedSubject, arabicSubject)
	}

	parsedFrom, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || parsedFrom.Name != fromName || parsedFrom.Address != env.From.Address {
		t.Errorf("From = %+v (err=%v), want {%q %q}", parsedFrom, err, fromName, env.From.Address)
	}
	parsedTo, err := mail.ParseAddress(msg.Header.Get("To"))
	if err != nil || parsedTo.Name != toName || parsedTo.Address != env.To.Address {
		t.Errorf("To = %+v (err=%v), want {%q %q}", parsedTo, err, toName, env.To.Address)
	}

	ct, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	if ct != "multipart/alternative" || params["boundary"] == "" {
		t.Fatalf("Content-Type = %q (%v), want multipart/alternative", ct, params)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])

	p1, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 1: %v", err)
	}
	b1, err := io.ReadAll(quotedprintable.NewReader(p1))
	if err != nil {
		t.Fatalf("read part 1: %v", err)
	}
	if strings.ReplaceAll(string(b1), "\r\n", "\n") != textBody {
		t.Errorf("part 1 = %q, want %q", string(b1), textBody)
	}

	p2, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 2: %v", err)
	}
	b2, err := io.ReadAll(quotedprintable.NewReader(p2))
	if err != nil {
		t.Fatalf("read part 2: %v", err)
	}
	if string(b2) != htmlBody {
		t.Errorf("part 2 = %q, want %q", string(b2), htmlBody)
	}
}

func TestPathTraversalAndInvalidIDRefusal(t *testing.T) {
	parent := t.TempDir()
	outDir := filepath.Join(parent, "outbox")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatalf("dir.New: %v", err)
	}

	badIDs := []messages.ID{
		"",
		"../escape",
		"../../etc/passwd",
		"../0123456789abcdef0123456789ab",
		"0123456789abcdef/123456789abcdef",
		"0123456789abcdef\\123456789abcdef",
		"0123456789abcdef0123456789abcde",   // 31 chars
		"0123456789abcdef0123456789abcdef0", // 33 chars
		"0123456789ABCDEF0123456789ABCDEF",  // uppercase hex
		"0123456789abcdef0123456789abcdeg",  // non-hex 'g'
		"0123456789abcdef0123456789abcde.",  // dot
	}

	for _, id := range badIDs {
		env := messages.Envelope{
			ID:   id,
			Kind: "test.sms",
			To:   messages.Recipient{Channel: messages.SMS, Address: "+201001234567"},
			Text: "should not be written",
		}
		err := tr.Deliver(context.Background(), env)
		if err == nil {
			t.Errorf("Deliver(ID=%q) succeeded, want error", id)
		}
		if !messages.IsPermanent(err) {
			t.Errorf("Deliver(ID=%q) err = %v, want Permanent error", id, err)
		}
	}

	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatalf("ReadDir(parent): %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("unexpected files or directories created in parent: %v", entries)
	}
}

func TestAtomicWriteLeavesNoTempFileOnFailure(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "atomic")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatalf("dir.New: %v", err)
	}

	const id = messages.ID("0123456789abcdef0123456789abcdef")
	// Pre-create a non-empty directory at the target file path (<id>.txt) so
	// os.CreateTemp, Write, Sync, and Close all succeed, and os.Rename fails.
	blockingDir := filepath.Join(outDir, string(id)+".txt")
	if err := os.MkdirAll(filepath.Join(blockingDir, "child"), 0o700); err != nil {
		t.Fatalf("MkdirAll(blockingDir): %v", err)
	}

	env := messages.Envelope{
		ID:   id,
		Kind: "test.sms",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201001234567"},
		Text: "hello world",
	}
	if err := tr.Deliver(context.Background(), env); err == nil {
		t.Fatal("Deliver succeeded when target path is a non-empty directory, want error")
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != string(id)+".txt" {
			t.Errorf("leftover temporary file in outbox dir after failed atomic write: %s", entry.Name())
		}
	}
}

type e2eConfig struct{}

func (e2eConfig) MessagesRetryAttempts() int            { return 3 }
func (e2eConfig) MessagesRetryMaxAge() time.Duration    { return time.Hour }
func (e2eConfig) MessagesAttemptTimeout() time.Duration { return 10 * time.Second }
func (e2eConfig) MessagesRetention() time.Duration      { return 24 * time.Hour }
func (e2eConfig) MessagesMaxSize() int                  { return 262144 }
func (e2eConfig) MessagesEmailFromAddress() string      { return "noreply@confab.example" }
func (e2eConfig) MessagesEmailFromName() string         { return "Confab" }
func (e2eConfig) MessagesEmailDomain() string           { return "confab.example" }

var (
	e2eSubjectKey = i18n.Key("messages.dir_e2e.welcome.subject", "Welcome to Confab, %s")
	e2eTextKey    = i18n.Key("messages.dir_e2e.welcome.text", "Hello %s, your talk is confirmed.")
)

type welcomeData struct {
	Name string
}

var e2eWelcomeKind = messages.Declare(messages.Spec[welcomeData]{
	Key:      "confab.dir_e2e_welcome",
	Channels: messages.Email,
	Subject: func(ctx context.Context, d welcomeData) string {
		return e2eSubjectKey.T(ctx, d.Name)
	},
	Text: func(ctx context.Context, d welcomeData) string {
		return e2eTextKey.T(ctx, d.Name)
	},
	HTML: func(ctx context.Context, d welcomeData) messages.Renderer {
		return messages.EmailLayout(nil, e2eSubjectKey.T(ctx, d.Name), e2eTextKey.T(ctx, d.Name), "CONFAB-2026")
	},
})

func TestEndToEndMessagesNewSendFlushReadEML(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "outbox.db")
	db, err := bbolt.Open(dbPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	defer db.Close()

	mailDir := filepath.Join(tmp, "mail")
	dirTransport, err := dir.New(dirCfg{path: mailDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatalf("dir.New: %v", err)
	}

	tr := i18ntest.New(t, i18n.Locale{Code: "en", NativeName: "English"})
	m, err := messages.New(
		db,
		e2eConfig{},
		tr,
		messages.WithTransport(messages.Email, dirTransport),
		messages.WithLogger(silentLogger()),
	)
	if err != nil {
		t.Fatalf("messages.New: %v", err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "layla@example.com",
		Name:    "Layla Hassan",
	}, e2eWelcomeKind.With(welcomeData{Name: "Layla"}))
	if err != nil {
		t.Fatalf("m.Send: %v", err)
	}

	if err := m.Flush(ctx); err != nil {
		t.Fatalf("m.Flush: %v", err)
	}

	rec, err := m.Record(ctx, id)
	if err != nil {
		t.Fatalf("m.Record: %v", err)
	}
	if rec.State != messages.Sent {
		t.Fatalf("rec.State = %q, want %q", rec.State, messages.Sent)
	}

	emlPath := filepath.Join(mailDir, string(id)+".eml")
	checkFileMode0600(t, emlPath)
	raw, err := os.ReadFile(emlPath)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", emlPath, err)
	}

	parsed, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage: %v", err)
	}
	if got := parsed.Header.Get("Subject"); got != "Welcome to Confab, Layla" {
		t.Errorf("Subject = %q, want %q", got, "Welcome to Confab, Layla")
	}
	wantMsgID := "<" + string(id) + "@confab.example>"
	if got := parsed.Header.Get("Message-ID"); got != wantMsgID {
		t.Errorf("Message-ID = %q, want %q", got, wantMsgID)
	}
	ct, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	if ct != "multipart/alternative" {
		t.Fatalf("Content-Type = %q, want multipart/alternative", ct)
	}
	mr := multipart.NewReader(parsed.Body, params["boundary"])
	part1, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 1: %v", err)
	}
	textBytes, err := io.ReadAll(quotedprintable.NewReader(part1))
	if err != nil {
		t.Fatalf("read part 1: %v", err)
	}
	if got := strings.ReplaceAll(string(textBytes), "\r\n", "\n"); got != "Hello Layla, your talk is confirmed." {
		t.Errorf("text part = %q, want %q", got, "Hello Layla, your talk is confirmed.")
	}
	part2, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 2: %v", err)
	}
	htmlBytes, err := io.ReadAll(quotedprintable.NewReader(part2))
	if err != nil {
		t.Fatalf("read part 2: %v", err)
	}
	if !strings.Contains(string(htmlBytes), "CONFAB-2026") {
		t.Errorf("html part missing highlight CONFAB-2026: %s", string(htmlBytes))
	}
}
