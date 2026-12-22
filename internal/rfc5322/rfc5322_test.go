package rfc5322

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/messages"
	"github.com/epistemer/messages/internal/testtext"
)

func TestBuildTextOnly(t *testing.T) {
	date := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	env := messages.Envelope{
		ID:        "0123456789abcdef0123456789abcdef",
		MessageID: "<0123456789abcdef0123456789abcdef@confab.example>",
		From:      messages.Sender{Name: "Confab", Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: "Layla", Address: "layla@example.com"},
		Subject:   "Your sign-in code",
		Text:      "Your sign-in code is 842913.\n",
	}

	raw, err := Build(env, date)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}

	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage: %v", err)
	}
	if got := msg.Header.Get("Date"); got != "Sun, 29 Nov 2026 18:00:00 +0000" {
		t.Errorf("Date = %q, want %q", got, "Sun, 29 Nov 2026 18:00:00 +0000")
	}
	if got := msg.Header.Get("Message-ID"); got != env.MessageID {
		t.Errorf("Message-ID = %q, want %q", got, env.MessageID)
	}
	ct, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	if ct != "text/plain" || params["charset"] != "utf-8" {
		t.Errorf("Content-Type = %q (%v), want text/plain; charset=utf-8", ct, params)
	}
	if got := msg.Header.Get("Content-Transfer-Encoding"); got != "quoted-printable" {
		t.Errorf("Content-Transfer-Encoding = %q, want quoted-printable", got)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatalf("read qp body: %v", err)
	}
	if strings.ReplaceAll(string(body), "\r\n", "\n") != env.Text {
		t.Errorf("body = %q, want %q", string(body), env.Text)
	}
}

func TestBuildMultipartAlternativeArabic(t *testing.T) {
	date := time.Date(2026, 11, 29, 18, 0, 0, 0, time.UTC)
	var (
		arabicSubject = testtext.Arabic("your talk is accepted: systems design")
		fromName      = testtext.Arabic("confab conference")
		toName        = testtext.Arabic("dr. layla hassan")
		textBody      = testtext.Arabic("hello dr. layla, your talk is in the program") + ".\n"
		htmlBody      = "<!doctype html><html lang=\"ar\" dir=\"rtl\"><body><p>" + testtext.Arabic("hello") + " <strong>" + testtext.Arabic("dr. layla") + "</strong></p></body></html>"
	)
	env := messages.Envelope{
		ID:        "abcdef0123456789abcdef0123456789",
		MessageID: "<abcdef0123456789abcdef0123456789@confab.example>",
		From:      messages.Sender{Name: fromName, Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: toName, Address: "layla@example.com"},
		Subject:   arabicSubject,
		Text:      textBody,
		HTML:      htmlBody,
	}

	raw, err := Build(env, date)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if !strings.Contains(strings.ToLower(string(raw)), "=?utf-8?q?") {
		t.Errorf("raw message missing RFC 2047 QEncoding header:\n%s", string(raw))
	}

	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage: %v", err)
	}
	dec := new(mime.WordDecoder)
	decodedSubj, err := dec.DecodeHeader(msg.Header.Get("Subject"))
	if err != nil {
		t.Fatalf("DecodeHeader(Subject): %v", err)
	}
	if decodedSubj != arabicSubject {
		t.Errorf("decoded Subject = %q, want %q", decodedSubj, arabicSubject)
	}
	parsedFrom, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || parsedFrom.Name != fromName || parsedFrom.Address != env.From.Address {
		t.Errorf("parsed From = %+v (err=%v), want {%q %q}", parsedFrom, err, fromName, env.From.Address)
	}
	parsedTo, err := mail.ParseAddress(msg.Header.Get("To"))
	if err != nil || parsedTo.Name != toName || parsedTo.Address != env.To.Address {
		t.Errorf("parsed To = %+v (err=%v), want {%q %q}", parsedTo, err, toName, env.To.Address)
	}

	ct, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	if ct != "multipart/alternative" || params["boundary"] == "" {
		t.Fatalf("Content-Type = %q (%v), want multipart/alternative with boundary", ct, params)
	}

	mr := multipart.NewReader(msg.Body, params["boundary"])
	part1, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 1: %v", err)
	}
	if got := part1.Header.Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Errorf("part 1 Content-Type = %q", got)
	}
	p1Bytes, err := io.ReadAll(quotedprintable.NewReader(part1))
	if err != nil {
		t.Fatalf("read part 1: %v", err)
	}
	if strings.ReplaceAll(string(p1Bytes), "\r\n", "\n") != textBody {
		t.Errorf("part 1 body = %q, want %q", string(p1Bytes), textBody)
	}

	part2, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 2: %v", err)
	}
	if got := part2.Header.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("part 2 Content-Type = %q", got)
	}
	p2Bytes, err := io.ReadAll(quotedprintable.NewReader(part2))
	if err != nil {
		t.Fatalf("read part 2: %v", err)
	}
	if string(p2Bytes) != htmlBody {
		t.Errorf("part 2 body = %q, want %q", string(p2Bytes), htmlBody)
	}
	if _, err := mr.NextPart(); err != io.EOF {
		t.Errorf("expected EOF after 2 parts, got %v", err)
	}
}

func TestValidateControlBytesAndAddresses(t *testing.T) {
	base := messages.Envelope{
		MessageID: "<id@confab.example>",
		From:      messages.Sender{Name: "Confab", Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: "Layla", Address: "layla@example.com"},
		Subject:   "Welcome",
		Text:      "Hello",
	}

	controlCases := []struct {
		name   string
		mutate func(*messages.Envelope)
	}{
		{"From.Name_CR", func(e *messages.Envelope) { e.From.Name = "Confab\rBcc: a@b.c" }},
		{"From.Name_LF", func(e *messages.Envelope) { e.From.Name = "Confab\nBcc: a@b.c" }},
		{"From.Name_NUL", func(e *messages.Envelope) { e.From.Name = "Confab\x00" }},
		{"From.Name_DEL", func(e *messages.Envelope) { e.From.Name = "Confab\x7f" }},
		{"From.Address_LF", func(e *messages.Envelope) { e.From.Address = "noreply@confab.example\n" }},
		{"To.Name_CRLF", func(e *messages.Envelope) { e.To.Name = "Layla\r\nBcc: a@b.c" }},
		{"To.Address_TAB", func(e *messages.Envelope) { e.To.Address = "layla\t@example.com" }},
		{"Subject_LF", func(e *messages.Envelope) { e.Subject = "Subj\nBcc: a@b.c" }},
		{"Subject_DEL", func(e *messages.Envelope) { e.Subject = "Subj\x7f" }},
		{"MessageID_CRLF", func(e *messages.Envelope) { e.MessageID = "<id@confab.example>\r\n" }},
	}

	for _, tc := range controlCases {
		t.Run(tc.name, func(t *testing.T) {
			env := base
			tc.mutate(&env)
			_, err := Build(env, time.Now())
			if !errors.Is(err, messages.ErrControlChar) {
				t.Errorf("Build(%s) err = %v, want ErrControlChar", tc.name, err)
			}
		})
	}

	addrCases := []struct {
		name   string
		mutate func(*messages.Envelope)
	}{
		{"From_with_display_name", func(e *messages.Envelope) { e.From.Address = "Confab <noreply@confab.example>" }},
		{"To_with_angle_brackets", func(e *messages.Envelope) { e.To.Address = "<layla@example.com>" }},
		{"To_empty", func(e *messages.Envelope) { e.To.Address = "" }},
		{"From_invalid", func(e *messages.Envelope) { e.From.Address = "not-an-email" }},
	}

	for _, tc := range addrCases {
		t.Run(tc.name, func(t *testing.T) {
			env := base
			tc.mutate(&env)
			_, err := Build(env, time.Now())
			if !errors.Is(err, messages.ErrInvalidAddress) {
				t.Errorf("Build(%s) err = %v, want ErrInvalidAddress", tc.name, err)
			}
		})
	}
}
