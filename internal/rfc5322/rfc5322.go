// Package rfc5322 validates and serializes an Email messages.Envelope into
// RFC 5322 message bytes (text/plain or multipart/alternative with
// quoted-printable UTF-8 parts and RFC 2047 headers), shared by messages/smtp
// and messages/dir (D19, ADR 0002).
package rfc5322

import (
	"bytes"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"time"

	"github.com/epistemer/messages"
)

// Validate checks that every header field of e (From, To, Subject, and
// MessageID) is free of ASCII control bytes (< 0x20 or 0x7f) and that
// From.Address and To.Address are bare RFC 5322 addresses.
func Validate(e messages.Envelope) error {
	if hasControlChar(e.From.Name) || hasControlChar(e.To.Name) ||
		hasControlChar(e.Subject) || hasControlChar(e.MessageID) {
		return messages.ErrControlChar
	}
	if err := validateBareAddress(e.From.Address); err != nil {
		return err
	}
	if err := validateBareAddress(e.To.Address); err != nil {
		return err
	}
	return nil
}

// Build validates e and serializes it as an RFC 5322 message stamped with
// date. When e.HTML is empty, it produces a single text/plain; charset=utf-8
// quoted-printable body; otherwise it produces a multipart/alternative message
// containing text/plain and text/html quoted-printable UTF-8 parts.
func Build(e messages.Envelope, date time.Time) ([]byte, error) {
	if err := Validate(e); err != nil {
		return nil, err
	}
	if date.IsZero() {
		date = time.Now()
	}

	var buf bytes.Buffer
	from := (&mail.Address{Name: e.From.Name, Address: e.From.Address}).String()
	to := (&mail.Address{Name: e.To.Name, Address: e.To.Address}).String()
	subj := mime.QEncoding.Encode("utf-8", e.Subject)

	fmt.Fprintf(&buf, "Date: %s\r\n", date.UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", to)
	if e.MessageID != "" {
		fmt.Fprintf(&buf, "Message-ID: %s\r\n", e.MessageID)
	}
	fmt.Fprintf(&buf, "Subject: %s\r\n", subj)
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\n")

	if e.HTML == "" {
		fmt.Fprintf(&buf, "Content-Type: text/plain; charset=utf-8\r\n")
		fmt.Fprintf(&buf, "Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		qp := quotedprintable.NewWriter(&buf)
		if _, err := qp.Write([]byte(e.Text)); err != nil {
			return nil, err
		}
		if err := qp.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	mw := multipart.NewWriter(&buf)
	fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", mw.Boundary())

	if err := writeQPPart(mw, "text/plain; charset=utf-8", e.Text); err != nil {
		return nil, err
	}
	if err := writeQPPart(mw, "text/html; charset=utf-8", e.HTML); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeQPPart(mw *multipart.Writer, contentType, body string) error {
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Type", contentType)
	hdr.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, err := mw.CreatePart(hdr)
	if err != nil {
		return err
	}
	qp := quotedprintable.NewWriter(pw)
	if _, err := qp.Write([]byte(body)); err != nil {
		return err
	}
	return qp.Close()
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validateBareAddress(addr string) error {
	if hasControlChar(addr) {
		return messages.ErrControlChar
	}
	parsed, err := mail.ParseAddress(addr)
	if err != nil || parsed.Name != "" || parsed.Address != addr {
		return messages.ErrInvalidAddress
	}
	return nil
}
