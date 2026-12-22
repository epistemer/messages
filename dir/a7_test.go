package dir_test

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/epistemer/messages"
	"github.com/epistemer/messages/dir"
	"github.com/epistemer/messages/internal/testtext"
)

// An Email also gets a decoded <id>.txt beside its .eml (amendment A7): the
// text a person copies a link from, equal to what the sender wrote and to what
// a mail client shows from the .eml's own text part.
func TestEmailWritesDecodedTextBesideTheEml(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "outbox")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatal(err)
	}
	const id = messages.ID("0123456789abcdef0123456789abcdef")
	// A link long enough for quoted-printable to cut it, with `=` and `&` in
	// it, then Arabic text and an emoji.
	link := "https://confab.example/admin/staff/accept?token=" + strings.Repeat("aB3_-", 30) + "==&next=%2Fadmin"
	env := messages.Envelope{
		ID:        id,
		MessageID: "<0123456789abcdef0123456789abcdef@confab.example>",
		Kind:      "confab.staff_invitation",
		From:      messages.Sender{Name: "Confab", Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: testtext.Arabic("layla"), Address: "layla@example.com"},
		Subject:   testtext.Arabic("invitation to confab"),
		Text:      testtext.Arabic("hello layla,") + "\n" + testtext.Arabic("open the link") + ": " + link + "\n" + testtext.Arabic("thanks") + " 🙏",
	}
	if err := tr.Deliver(context.Background(), env); err != nil {
		t.Fatal(err)
	}

	txtPath := filepath.Join(outDir, string(id)+".txt")
	checkFileMode0600(t, txtPath)
	txt, err := os.ReadFile(txtPath)
	if err != nil {
		t.Fatal(err)
	}
	head, body, ok := strings.Cut(string(txt), "\n\n")
	if !ok {
		t.Fatalf("no blank line between header and text: %q", txt)
	}
	for _, want := range []string{"To: layla@example.com", "Subject: " + env.Subject, "Kind: confab.staff_invitation", "Id: " + string(id)} {
		if !strings.Contains(head, want) {
			t.Errorf("header lacks %q: %q", want, head)
		}
	}
	if strings.TrimSuffix(body, "\n") != env.Text {
		t.Errorf("decoded text = %q, want %q", body, env.Text)
	}
	if !strings.Contains(body, link) {
		t.Errorf("the link is not on one piece in the decoded file")
	}

	// The .eml is still there and its own text part decodes to the same text.
	eml, err := os.ReadFile(filepath.Join(outDir, string(id)+".eml"))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(eml))
	if err != nil {
		t.Fatal(err)
	}
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	var plain string
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(msg.Body, params["boundary"])
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(part.Header.Get("Content-Type"), "text/plain") {
				b, err := io.ReadAll(quotedprintable.NewReader(part))
				if err != nil {
					t.Fatal(err)
				}
				plain = strings.ReplaceAll(string(b), "\r\n", "\n")
			}
		}
	} else {
		b, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
		if err != nil {
			t.Fatal(err)
		}
		plain = strings.ReplaceAll(string(b), "\r\n", "\n")
	}
	if strings.TrimSuffix(plain, "\n") != strings.TrimSuffix(body, "\n") {
		t.Errorf("the .eml's text part and the .txt differ:\n eml %q\n txt %q", plain, body)
	}
	// And the raw .eml is what the finding says it is: the link is cut and
	// encoded there, which is why the .txt exists.
	if bytes.Contains(eml, []byte(link)) {
		t.Errorf("the .eml carries the link intact; the encoding this amendment works around has gone")
	}
}

// A header value can't smuggle a line into the decoded file.
func TestDecodedHeaderKeepsOneLinePerValue(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "outbox")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatal(err)
	}
	const id = messages.ID("fedcba9876543210fedcba9876543210")
	env := messages.Envelope{
		ID: id, MessageID: "<fedcba9876543210fedcba9876543210@confab.example>", Kind: "k",
		From: messages.Sender{Address: "noreply@confab.example"},
		To:   messages.Recipient{Channel: messages.Email, Address: "a@example.com"},
		// The real pipeline refuses control bytes before this point; the
		// decoded file defends itself anyway.
		Subject: "one\ntwo", Text: "body",
	}
	// Build refuses a CR/LF in a header (the .eml path), so the delivery
	// fails before any file is written; assert nothing half-written stays.
	if err := tr.Deliver(context.Background(), env); err == nil {
		txt, _ := os.ReadFile(filepath.Join(outDir, string(id)+".txt"))
		if strings.Count(strings.SplitN(string(txt), "\n\n", 2)[0], "\n") != 3 {
			t.Errorf("a header value spilled onto another line: %q", txt)
		}
		return
	}
	entries, _ := os.ReadDir(outDir)
	for _, e := range entries {
		t.Errorf("a failed delivery left %s behind", e.Name())
	}
}

// An SMS keeps its exact-text .txt, and writes nothing else.
func TestSMSStillWritesOnlyItsText(t *testing.T) {
	outDir := filepath.Join(t.TempDir(), "outbox")
	tr, err := dir.New(dirCfg{path: outDir}, dir.WithLogger(silentLogger()))
	if err != nil {
		t.Fatal(err)
	}
	const id = messages.ID("aaaaaaaaaaaaaaaa1111111111111111")
	env := messages.Envelope{ID: id, Kind: "k", To: messages.Recipient{Channel: messages.SMS, Address: "+201001234567"}, Text: "code 123456"}
	if err := tr.Deliver(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(outDir)
	if len(entries) != 1 || entries[0].Name() != string(id)+".txt" {
		t.Fatalf("an SMS wrote %v, want only its .txt", entries)
	}
	if b, _ := os.ReadFile(filepath.Join(outDir, string(id)+".txt")); string(b) != env.Text {
		t.Errorf("SMS .txt = %q, want exactly %q", b, env.Text)
	}
}
