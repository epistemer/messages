// Package s3authmessages prototypes messages, messages/dir, and
// messages/authmessages for Spike S3 (brief.md §4-§9, §12 S3).
package s3authmessages

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/epistemer/auth"
	"github.com/epistemer/i18n"
	"go.etcd.io/bbolt"
)

// --- Stand-in messages model and outbox (brief.md §4-§6) ---

type ID string

type Channel int

const (
	Email Channel = 1 << iota
	SMS
)

func (c Channel) String() string {
	switch c {
	case Email:
		return "email"
	case SMS:
		return "sms"
	default:
		return fmt.Sprintf("channel(%d)", int(c))
	}
}

type State string

const (
	Queued    State = "queued"
	Sent      State = "sent"
	Failed    State = "failed"
	Expired   State = "expired"
	Cancelled State = "cancelled"
	Lost      State = "lost"
)

type SenderAddr struct {
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
}

type Recipient struct {
	Channel Channel `json:"channel"`
	Address string  `json:"address"`
	Name    string  `json:"name,omitempty"`
	Locale  string  `json:"locale,omitempty"`
}

type Renderer interface {
	Render(ctx context.Context, w io.Writer) error
}

type RendererFunc func(ctx context.Context, w io.Writer) error

func (f RendererFunc) Render(ctx context.Context, w io.Writer) error {
	return f(ctx, w)
}

type Spec[D any] struct {
	Key      string
	Channels Channel
	Secret   bool
	Subject  func(ctx context.Context, d D) string
	Text     func(ctx context.Context, d D) string
	HTML     func(ctx context.Context, d D) Renderer
}

type Kind[D any] struct {
	spec Spec[D]
}

func Declare[D any](spec Spec[D]) *Kind[D] {
	if spec.Key == "" {
		panic("messages: missing Key")
	}
	if spec.Text == nil {
		panic("messages: missing Text")
	}
	if spec.Channels&Email != 0 && spec.Subject == nil {
		panic("messages: Email kind without Subject")
	}
	if spec.HTML != nil && spec.Channels&Email == 0 {
		panic("messages: HTML on non-Email kind")
	}
	return &Kind[D]{spec: spec}
}

func (k *Kind[D]) With(d D) Message {
	return Message{
		key:      k.spec.Key,
		channels: k.spec.Channels,
		secret:   k.spec.Secret,
		render: func(ctx context.Context, ch Channel) (string, string, string, error) {
			var subj, htmlStr string
			if ch == Email && k.spec.Subject != nil {
				subj = k.spec.Subject(ctx, d)
			}
			txt := k.spec.Text(ctx, d)
			if ch == Email && k.spec.HTML != nil {
				r := k.spec.HTML(ctx, d)
				if r != nil {
					var buf bytes.Buffer
					if err := r.Render(ctx, &buf); err != nil {
						return "", "", "", err
					}
					if buf.Len() == 0 {
						return "", "", "", errors.New("messages: HTML renderer produced empty output")
					}
					htmlStr = buf.String()
				}
			}
			return subj, txt, htmlStr, nil
		},
	}
}

type Message struct {
	key       string
	channels  Channel
	secret    bool
	notBefore time.Time
	notAfter  time.Time
	render    func(ctx context.Context, ch Channel) (subject, text, htmlBody string, err error)
}

func (m Message) NotBefore(t time.Time) Message {
	m.notBefore = t
	return m
}

func (m Message) NotAfter(t time.Time) Message {
	m.notAfter = t
	return m
}

type Envelope struct {
	ID        ID         `json:"id"`
	MessageID string     `json:"message_id"`
	Kind      string     `json:"kind"`
	From      SenderAddr `json:"from"`
	To        Recipient  `json:"to"`
	Subject   string     `json:"subject"`
	Text      string     `json:"text"`
	HTML      string     `json:"html,omitempty"`
	Attempt   int        `json:"attempt"`
}

type Record struct {
	ID       ID        `json:"id"`
	Kind     string    `json:"kind"`
	Channel  Channel   `json:"channel"`
	State    State     `json:"state"`
	Attempts int       `json:"attempts"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
}

type Transport interface {
	Deliver(ctx context.Context, e Envelope) error
}

var (
	topBucket     = []byte("messages")
	recordsBucket = []byte("records")
	bodiesBucket  = []byte("bodies")
	e164Re        = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)
)

type storedItem struct {
	Envelope  Envelope  `json:"envelope"`
	NotBefore time.Time `json:"not_before"`
	NotAfter  time.Time `json:"not_after"`
}

type memItem struct {
	Record Record
	Body   storedItem
}

type Messages struct {
	db         *bbolt.DB
	tr         *i18n.Translator
	from       SenderAddr
	domain     string
	now        func() time.Time
	transports map[Channel]Transport

	mu      sync.Mutex
	secrets map[ID]*memItem
}

func NewMessages(db *bbolt.DB, tr *i18n.Translator, from SenderAddr, domain string, now func() time.Time, transports map[Channel]Transport) (*Messages, error) {
	if tr == nil {
		return nil, errors.New("messages: nil translator")
	}
	if now == nil {
		now = time.Now
	}
	if domain == "" {
		if at := strings.LastIndexByte(from.Address, '@'); at >= 0 {
			domain = from.Address[at+1:]
		} else {
			domain = "localhost"
		}
	}
	if err := db.Update(func(tx *bbolt.Tx) error {
		root, err := tx.CreateBucketIfNotExists(topBucket)
		if err != nil {
			return err
		}
		if _, err := root.CreateBucketIfNotExists(recordsBucket); err != nil {
			return err
		}
		_, err = root.CreateBucketIfNotExists(bodiesBucket)
		return err
	}); err != nil {
		return nil, err
	}
	return &Messages{
		db:         db,
		tr:         tr,
		from:       from,
		domain:     domain,
		now:        now,
		transports: transports,
		secrets:    make(map[ID]*memItem),
	}, nil
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validateAddress(ch Channel, addr string) error {
	if hasControlChar(addr) {
		return errors.New("messages: control character in address")
	}
	switch ch {
	case Email:
		parsed, err := mail.ParseAddress(addr)
		if err != nil || parsed.Name != "" || parsed.Address != addr {
			return fmt.Errorf("messages: invalid bare email address %q", addr)
		}
		return nil
	case SMS:
		if !e164Re.MatchString(addr) {
			return fmt.Errorf("messages: invalid E.164 SMS address %q", addr)
		}
		return nil
	default:
		return fmt.Errorf("messages: unsupported channel %v", ch)
	}
}

func newID() (ID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ID(hex.EncodeToString(b[:])), nil
}

func (m *Messages) Send(ctx context.Context, to Recipient, msg Message) (ID, error) {
	if to.Channel == 0 || msg.channels&to.Channel == 0 {
		return "", fmt.Errorf("messages: channel %s not allowed for kind %s", to.Channel, msg.key)
	}
	if _, ok := m.transports[to.Channel]; !ok {
		return "", fmt.Errorf("messages: no transport for channel %s", to.Channel)
	}
	if err := validateAddress(to.Channel, to.Address); err != nil {
		return "", err
	}
	if hasControlChar(to.Name) || hasControlChar(m.from.Name) {
		return "", errors.New("messages: control character in display name")
	}

	now := m.now()
	if msg.secret && msg.notAfter.IsZero() {
		return "", errors.New("messages: secret kind requires NotAfter")
	}
	if !msg.notAfter.IsZero() && !msg.notAfter.After(now) {
		return "", errors.New("messages: NotAfter already past")
	}
	if !msg.notAfter.IsZero() && !msg.notBefore.IsZero() && !msg.notAfter.After(msg.notBefore) {
		return "", errors.New("messages: NotAfter must be after NotBefore")
	}

	// Render at Send in the recipient's locale (brief §6).
	loc := m.tr.Match(to.Locale)
	rctx := i18n.WithContext(ctx, m.tr, loc)
	subj, txt, htmlBody, err := msg.render(rctx, to.Channel)
	if err != nil {
		return "", err
	}
	if hasControlChar(subj) {
		return "", errors.New("messages: control character in subject")
	}

	id, err := newID()
	if err != nil {
		return "", err
	}

	env := Envelope{
		ID:        id,
		MessageID: fmt.Sprintf("<%s@%s>", id, m.domain),
		Kind:      msg.key,
		From:      m.from,
		To:        to,
		Subject:   subj,
		Text:      txt,
		HTML:      htmlBody,
	}
	rec := Record{
		ID:      id,
		Kind:    msg.key,
		Channel: to.Channel,
		State:   Queued,
		Created: now,
		Updated: now,
	}
	item := storedItem{
		Envelope:  env,
		NotBefore: msg.notBefore,
		NotAfter:  msg.notAfter,
	}

	// Secret kinds stay in memory only and never touch bbolt (brief §5.4).
	if msg.secret {
		m.mu.Lock()
		m.secrets[id] = &memItem{Record: rec, Body: item}
		m.mu.Unlock()
		return id, nil
	}

	recBytes, err := json.Marshal(rec)
	if err != nil {
		return "", err
	}
	bodyBytes, err := json.Marshal(item)
	if err != nil {
		return "", err
	}
	err = m.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(topBucket)
		if err := root.Bucket(recordsBucket).Put([]byte(id), recBytes); err != nil {
			return err
		}
		return root.Bucket(bodiesBucket).Put([]byte(id), bodyBytes)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// Flush delivers every due message now (brief §5.1).
func (m *Messages) Flush(ctx context.Context) error {
	now := m.now()

	// 1. Deliver in-memory secret messages.
	m.mu.Lock()
	var secretIDs []ID
	for id, item := range m.secrets {
		if item.Record.State == Queued && !item.Body.NotBefore.After(now) {
			secretIDs = append(secretIDs, id)
		}
	}
	m.mu.Unlock()

	for _, id := range secretIDs {
		m.mu.Lock()
		item, ok := m.secrets[id]
		if !ok || item.Record.State != Queued {
			m.mu.Unlock()
			continue
		}
		if !item.Body.NotAfter.IsZero() && !item.Body.NotAfter.After(now) {
			item.Record.State = Expired
			item.Record.Updated = now
			item.Body = storedItem{}
			m.mu.Unlock()
			continue
		}
		item.Record.Attempts++
		item.Record.Updated = now
		env := item.Body.Envelope
		env.Attempt = item.Record.Attempts
		m.mu.Unlock()

		tr := m.transports[env.To.Channel]
		err := tr.Deliver(ctx, env)

		m.mu.Lock()
		if err == nil {
			item.Record.State = Sent
			item.Record.Updated = now
			item.Body = storedItem{}
		} else {
			item.Record.State = Failed
			item.Record.Updated = now
		}
		m.mu.Unlock()
		if err != nil {
			return err
		}
	}

	// 2. Deliver bbolt-persisted ordinary messages.
	var due []storedItem
	err := m.db.View(func(tx *bbolt.Tx) error {
		bb := tx.Bucket(topBucket).Bucket(bodiesBucket)
		return bb.ForEach(func(k, v []byte) error {
			var item storedItem
			if err := json.Unmarshal(v, &item); err != nil {
				return err
			}
			if !item.NotBefore.After(now) {
				due = append(due, item)
			}
			return nil
		})
	})
	if err != nil {
		return err
	}

	for _, item := range due {
		id := item.Envelope.ID
		var env Envelope
		var expired bool
		err := m.db.Update(func(tx *bbolt.Tx) error {
			root := tx.Bucket(topBucket)
			rb := root.Bucket(recordsBucket)
			bb := root.Bucket(bodiesBucket)
			rawRec := rb.Get([]byte(id))
			if rawRec == nil {
				return nil
			}
			var rec Record
			if err := json.Unmarshal(rawRec, &rec); err != nil {
				return err
			}
			if !item.NotAfter.IsZero() && !item.NotAfter.After(now) {
				rec.State = Expired
				rec.Updated = now
				b, _ := json.Marshal(rec)
				_ = rb.Put([]byte(id), b)
				_ = bb.Delete([]byte(id))
				expired = true
				return nil
			}
			rec.Attempts++
			rec.Updated = now
			b, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := rb.Put([]byte(id), b); err != nil {
				return err
			}
			env = item.Envelope
			env.Attempt = rec.Attempts
			return nil
		})
		if err != nil {
			return err
		}
		if expired {
			continue
		}

		tr := m.transports[env.To.Channel]
		derr := tr.Deliver(ctx, env)

		err = m.db.Update(func(tx *bbolt.Tx) error {
			root := tx.Bucket(topBucket)
			rb := root.Bucket(recordsBucket)
			bb := root.Bucket(bodiesBucket)
			var rec Record
			if raw := rb.Get([]byte(id)); raw != nil {
				_ = json.Unmarshal(raw, &rec)
			}
			if derr == nil {
				rec.State = Sent
			} else {
				rec.State = Failed
			}
			rec.Updated = now
			b, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := rb.Put([]byte(id), b); err != nil {
				return err
			}
			return bb.Delete([]byte(id))
		})
		if err != nil {
			return err
		}
		if derr != nil {
			return derr
		}
	}
	return nil
}

func (m *Messages) Record(ctx context.Context, id ID) (Record, error) {
	m.mu.Lock()
	if item, ok := m.secrets[id]; ok {
		r := item.Record
		m.mu.Unlock()
		return r, nil
	}
	m.mu.Unlock()

	var rec Record
	err := m.db.View(func(tx *bbolt.Tx) error {
		raw := tx.Bucket(topBucket).Bucket(recordsBucket).Get([]byte(id))
		if raw == nil {
			return errors.New("messages: record not found")
		}
		return json.Unmarshal(raw, &rec)
	})
	return rec, err
}

// --- messages/dir transport and stdlib MIME builder (brief.md §5.2, ADR 0002) ---

type DirTransport struct {
	Path string
	Now  func() time.Time
}

func (d *DirTransport) Deliver(_ context.Context, e Envelope) error {
	if err := os.MkdirAll(d.Path, 0o700); err != nil {
		return err
	}
	var (
		ext  string
		data []byte
		err  error
	)
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	switch e.To.Channel {
	case Email:
		ext = ".eml"
		data, err = BuildMIME(e, now())
		if err != nil {
			return err
		}
	case SMS:
		ext = ".txt"
		data = []byte(e.Text)
	default:
		return fmt.Errorf("dir: unsupported channel %s", e.To.Channel)
	}

	target := filepath.Join(d.Path, string(e.ID)+ext)
	tmp, err := os.CreateTemp(d.Path, ".tmp-"+string(e.ID)+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if tmpName != "" {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	tmpName = ""
	return nil
}

// BuildMIME serializes an email Envelope using the Go standard library
// (net/mail, mime.QEncoding, mime/multipart, mime/quotedprintable) as in ADR 0002.
func BuildMIME(e Envelope, date time.Time) ([]byte, error) {
	var buf bytes.Buffer
	from := (&mail.Address{Name: e.From.Name, Address: e.From.Address}).String()
	to := (&mail.Address{Name: e.To.Name, Address: e.To.Address}).String()
	subj := mime.QEncoding.Encode("utf-8", e.Subject)

	fmt.Fprintf(&buf, "Date: %s\r\n", date.UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", to)
	fmt.Fprintf(&buf, "Message-ID: %s\r\n", e.MessageID)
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

// --- Minimal email layout (brief.md §6) ---

// EmailLayout renders a minimal HTML email with dir ("rtl" or "ltr") and lang
// taken from i18n.Code(ctx).
func EmailLayout(appTitle i18n.Ter, heading, body, highlight string) Renderer {
	return RendererFunc(func(ctx context.Context, w io.Writer) error {
		loc := i18n.Code(ctx)
		lang := loc.Code
		if lang == "" {
			lang = "en"
		}
		dir := "ltr"
		if loc.RTL {
			dir = "rtl"
		}
		var title string
		if appTitle != nil {
			title = appTitle.T(ctx)
		}
		_, err := fmt.Fprintf(w, `<!DOCTYPE html><html lang=%q dir=%q><head><meta charset="utf-8"><title>%s</title></head><body dir=%q style="font-family:sans-serif;margin:24px;color:#111827;"><div style="max-width:520px;margin:0 auto;border:1px solid #e5e7eb;border-radius:8px;padding:24px;"><div style="font-size:14px;color:#6b7280;margin-bottom:12px;">%s</div><h1 style="font-size:20px;margin:0 0 16px;">%s</h1><p style="font-size:16px;line-height:1.5;margin:0 0 16px;">%s</p>`,
			lang, dir, html.EscapeString(heading), dir,
			html.EscapeString(title),
			html.EscapeString(heading),
			html.EscapeString(body),
		)
		if err != nil {
			return err
		}
		if highlight != "" {
			if _, err := fmt.Fprintf(w, `<div dir="ltr" style="font-family:monospace;font-size:18px;background:#f3f4f6;padding:12px 16px;border-radius:6px;word-break:break-all;">%s</div>`, html.EscapeString(highlight)); err != nil {
				return err
			}
		}
		_, err = io.WriteString(w, `</div></body></html>`)
		return err
	})
}

// --- messages/authmessages prototype (brief.md §9) ---

var (
	L10nAppTitle = i18n.Key("branding.title", "Confab")

	L10nSignInCodeSubject = i18n.Key("messages.auth.sign_in_code.subject", "Your sign-in code")
	L10nSignInCodeText    = i18n.Key("messages.auth.sign_in_code.text", "Your sign-in code is %s.")

	L10nRecoveryCodeSubject = i18n.Key("messages.auth.recovery_code.subject", "Your account recovery code")
	L10nRecoveryCodeText    = i18n.Key("messages.auth.recovery_code.text", "Your recovery code is %s.")

	L10nRecoveryLinkSubject = i18n.Key("messages.auth.recovery_link.subject", "Reset your password")
	L10nRecoveryLinkText    = i18n.Key("messages.auth.recovery_link.text", "Open this link to reset your password: %s")

	L10nInvitationSubject = i18n.Key("messages.auth.invitation.subject", "You have been invited")
	L10nInvitationText    = i18n.Key("messages.auth.invitation.text", "Open this link to accept your invitation and set a password: %s")

	L10nPasswordChangedSubject = i18n.Key("messages.auth.password_changed.subject", "Your password was changed")
	L10nPasswordChangedText    = i18n.Key("messages.auth.password_changed.text", "The password on your account was changed. If this was not you, recover your account at once.")

	L10nNewDeviceSubject = i18n.Key("messages.auth.new_device.subject", "New sign-in from a device")
	L10nNewDeviceText    = i18n.Key("messages.auth.new_device.text", "A new device was remembered on your account.")

	L10nFactorAddedSubject = i18n.Key("messages.auth.factor_added.subject", "A second factor was added")
	L10nFactorAddedText    = i18n.Key("messages.auth.factor_added.text", "A new second factor was added to your account.")

	L10nFactorRemovedSubject = i18n.Key("messages.auth.factor_removed.subject", "A second factor was removed")
	L10nFactorRemovedText    = i18n.Key("messages.auth.factor_removed.text", "A second factor was removed from your account.")
)

type CodeData struct {
	Code string
}

type LinkData struct {
	URL string
}

var (
	SignInCodeKind = Declare(Spec[CodeData]{
		Key:      "auth.sign_in_code",
		Channels: Email | SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ CodeData) string { return L10nSignInCodeSubject.T(ctx) },
		Text:     func(ctx context.Context, d CodeData) string { return L10nSignInCodeText.T(ctx, d.Code) },
		HTML: func(ctx context.Context, d CodeData) Renderer {
			return EmailLayout(L10nAppTitle, L10nSignInCodeSubject.T(ctx), L10nSignInCodeText.T(ctx, d.Code), d.Code)
		},
	})

	RecoveryCodeKind = Declare(Spec[CodeData]{
		Key:      "auth.recovery_code",
		Channels: Email | SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ CodeData) string { return L10nRecoveryCodeSubject.T(ctx) },
		Text:     func(ctx context.Context, d CodeData) string { return L10nRecoveryCodeText.T(ctx, d.Code) },
		HTML: func(ctx context.Context, d CodeData) Renderer {
			return EmailLayout(L10nAppTitle, L10nRecoveryCodeSubject.T(ctx), L10nRecoveryCodeText.T(ctx, d.Code), d.Code)
		},
	})

	RecoveryLinkKind = Declare(Spec[LinkData]{
		Key:      "auth.recovery_link",
		Channels: Email | SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ LinkData) string { return L10nRecoveryLinkSubject.T(ctx) },
		Text:     func(ctx context.Context, d LinkData) string { return L10nRecoveryLinkText.T(ctx, d.URL) },
		HTML: func(ctx context.Context, d LinkData) Renderer {
			return EmailLayout(L10nAppTitle, L10nRecoveryLinkSubject.T(ctx), L10nRecoveryLinkText.T(ctx, d.URL), d.URL)
		},
	})

	InvitationKind = Declare(Spec[LinkData]{
		Key:      "auth.invitation",
		Channels: Email | SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ LinkData) string { return L10nInvitationSubject.T(ctx) },
		Text:     func(ctx context.Context, d LinkData) string { return L10nInvitationText.T(ctx, d.URL) },
		HTML: func(ctx context.Context, d LinkData) Renderer {
			return EmailLayout(L10nAppTitle, L10nInvitationSubject.T(ctx), L10nInvitationText.T(ctx, d.URL), d.URL)
		},
	})

	PasswordChangedKind = Declare(Spec[struct{}]{
		Key:      "auth.password_changed",
		Channels: Email | SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ struct{}) string { return L10nPasswordChangedSubject.T(ctx) },
		Text:     func(ctx context.Context, _ struct{}) string { return L10nPasswordChangedText.T(ctx) },
		HTML: func(ctx context.Context, _ struct{}) Renderer {
			return EmailLayout(L10nAppTitle, L10nPasswordChangedSubject.T(ctx), L10nPasswordChangedText.T(ctx), "")
		},
	})

	NewDeviceKind = Declare(Spec[struct{}]{
		Key:      "auth.new_device",
		Channels: Email | SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ struct{}) string { return L10nNewDeviceSubject.T(ctx) },
		Text:     func(ctx context.Context, _ struct{}) string { return L10nNewDeviceText.T(ctx) },
		HTML: func(ctx context.Context, _ struct{}) Renderer {
			return EmailLayout(L10nAppTitle, L10nNewDeviceSubject.T(ctx), L10nNewDeviceText.T(ctx), "")
		},
	})

	FactorAddedKind = Declare(Spec[struct{}]{
		Key:      "auth.factor_added",
		Channels: Email | SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ struct{}) string { return L10nFactorAddedSubject.T(ctx) },
		Text:     func(ctx context.Context, _ struct{}) string { return L10nFactorAddedText.T(ctx) },
		HTML: func(ctx context.Context, _ struct{}) Renderer {
			return EmailLayout(L10nAppTitle, L10nFactorAddedSubject.T(ctx), L10nFactorAddedText.T(ctx), "")
		},
	})

	FactorRemovedKind = Declare(Spec[struct{}]{
		Key:      "auth.factor_removed",
		Channels: Email | SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ struct{}) string { return L10nFactorRemovedSubject.T(ctx) },
		Text:     func(ctx context.Context, _ struct{}) string { return L10nFactorRemovedText.T(ctx) },
		HTML: func(ctx context.Context, _ struct{}) Renderer {
			return EmailLayout(L10nAppTitle, L10nFactorRemovedSubject.T(ctx), L10nFactorRemovedText.T(ctx), "")
		},
	})
)

// Links builds the URLs auth leaves to the app (brief.md §9).
type Links struct {
	Recovery   func(ctx context.Context, token string) (string, error)
	Invitation func(ctx context.Context, token string) (string, error)
}

// Locale returns a user's language; "" means the default (brief.md §9).
type Locale func(ctx context.Context, u auth.UserID) (string, error)

type AuthSender struct {
	m      *Messages
	links  Links
	locale Locale
}

// New returns an auth.Sender that sends auth's messages through m (brief.md §9).
func New(m *Messages, links Links, locale Locale) (auth.Sender, error) {
	if m == nil {
		return nil, errors.New("authmessages: nil Messages")
	}
	if links.Recovery == nil || links.Invitation == nil {
		return nil, errors.New("authmessages: nil function in Links")
	}
	return &AuthSender{
		m:      m,
		links:  links,
		locale: locale,
	}, nil
}

func mapChannel(ch auth.Channel) (Channel, error) {
	switch ch {
	case auth.ChannelEmail:
		return Email, nil
	case auth.ChannelSMS:
		return SMS, nil
	default:
		return 0, fmt.Errorf("authmessages: unknown auth.Channel %d", ch)
	}
}

func (s *AuthSender) Send(ctx context.Context, am auth.Message) error {
	ch, err := mapChannel(am.Channel)
	if err != nil {
		return err
	}

	var loc string
	if am.User != "" && s.locale != nil {
		loc, err = s.locale(ctx, am.User)
		if err != nil {
			return err
		}
	}
	// Fallback when Locale is nil, returns "", or message has no User:
	// if the request context already carries an i18n locale (from tr.Middleware()), use it.
	if loc == "" {
		if ctxLoc := i18n.Code(ctx); ctxLoc.Code != "" {
			loc = ctxLoc.Code
		}
	}

	var msg Message
	switch am.Kind {
	case auth.MsgSignInCode:
		msg = SignInCodeKind.With(CodeData{Code: am.Code}).NotAfter(am.Expires)
	case auth.MsgRecoveryCode:
		msg = RecoveryCodeKind.With(CodeData{Code: am.Code}).NotAfter(am.Expires)
	case auth.MsgRecoveryLink:
		u, err := s.links.Recovery(ctx, am.Token)
		if err != nil {
			return err
		}
		msg = RecoveryLinkKind.With(LinkData{URL: u}).NotAfter(am.Expires)
	case auth.MsgInvitation:
		u, err := s.links.Invitation(ctx, am.Token)
		if err != nil {
			return err
		}
		msg = InvitationKind.With(LinkData{URL: u}).NotAfter(am.Expires)
	case auth.MsgPasswordChanged:
		msg = PasswordChangedKind.With(struct{}{})
	case auth.MsgNewDevice:
		msg = NewDeviceKind.With(struct{}{})
	case auth.MsgFactorAdded:
		msg = FactorAddedKind.With(struct{}{})
	case auth.MsgFactorRemoved:
		msg = FactorRemovedKind.With(struct{}{})
	default:
		return fmt.Errorf("authmessages: unknown auth.MessageKind %d", am.Kind)
	}

	to := Recipient{
		Channel: ch,
		Address: am.To,
		Locale:  loc,
	}
	_, err = s.m.Send(ctx, to, msg)
	return err
}
