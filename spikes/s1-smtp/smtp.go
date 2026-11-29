// Package s1smtp compares a standard-library SMTP implementation
// (net/smtp + mime/multipart + mime.QEncoding) against github.com/wneessen/go-mail
// for Spike S1 of github.com/epistemer/messages.
package s1smtp

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"

	gomail "github.com/wneessen/go-mail"
)

// TLSMode selects the connection encryption mode (brief §8 messages.smtp.tls).
type TLSMode string

const (
	TLSStartTLS TLSMode = "starttls"
	TLSImplicit TLSMode = "implicit"
	TLSNone     TLSMode = "none"
)

// Config holds SMTP transport settings (brief §8 messages.smtp).
type Config struct {
	Host      string
	Port      int
	Username  string
	Password  string
	TLS       TLSMode
	Timeout   time.Duration
	TLSConfig *tls.Config // optional override for test RootCAs
}

// Address pairs an email address with an optional display name.
type Address struct {
	Name    string
	Address string
}

// Envelope is the rendered email envelope handed to a transport (brief §5.2).
type Envelope struct {
	MessageID string // "<id@domain>"
	From      Address
	To        Address
	Subject   string
	Text      string
	HTML      string
}

var (
	ErrControlChar   = errors.New("smtp: CR, LF or control character in header field")
	ErrInvalidAddr   = errors.New("smtp: address must be a bare RFC 5322 email address")
	ErrCleartextHost = errors.New("smtp: cleartext (tls: none) refused for non-loopback host")
	ErrCleartextAuth = errors.New("smtp: refusing to send credentials over cleartext (tls: none)")
	ErrNoSTARTTLS    = errors.New("smtp: server does not advertise STARTTLS")
)

func validateConfig(cfg Config) error {
	mode := cfg.TLS
	if mode == "" {
		mode = TLSStartTLS
	}
	if mode == TLSNone {
		if !isLoopbackHost(cfg.Host) {
			return fmt.Errorf("%w: %q", ErrCleartextHost, cfg.Host)
		}
		if cfg.Username != "" || cfg.Password != "" {
			return ErrCleartextAuth
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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
		return ErrControlChar
	}
	parsed, err := mail.ParseAddress(addr)
	if err != nil || parsed.Name != "" || parsed.Address != addr {
		return fmt.Errorf("%w: %q", ErrInvalidAddr, addr)
	}
	return nil
}

func validateEnvelope(e Envelope) error {
	if hasControlChar(e.From.Name) || hasControlChar(e.To.Name) ||
		hasControlChar(e.Subject) || hasControlChar(e.MessageID) {
		return ErrControlChar
	}
	if err := validateBareAddress(e.From.Address); err != nil {
		return err
	}
	if err := validateBareAddress(e.To.Address); err != nil {
		return err
	}
	return nil
}

// --- (a) Standard Library Implementation (net/smtp + mime/multipart + mime.QEncoding) ---

type StdlibTransport struct {
	cfg Config
}

func NewStdlib(cfg Config) (*StdlibTransport, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	return &StdlibTransport{cfg: cfg}, nil
}

func (t *StdlibTransport) Deliver(ctx context.Context, e Envelope) error {
	if err := validateConfig(t.cfg); err != nil {
		return err
	}
	if err := validateEnvelope(e); err != nil {
		return err
	}
	msg, err := buildMIME(e)
	if err != nil {
		return err
	}

	timeout := t.cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort(t.cfg.Host, fmt.Sprintf("%d", t.cfg.Port))
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	tlsCfg := t.tlsConfig()
	var client *smtp.Client
	switch t.cfg.TLS {
	case TLSImplicit:
		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		client, err = smtp.NewClient(tlsConn, t.cfg.Host)
		if err != nil {
			return err
		}
	case TLSStartTLS, "":
		client, err = smtp.NewClient(conn, t.cfg.Host)
		if err != nil {
			return err
		}
		if ok, _ := client.Extension("STARTTLS"); !ok {
			_ = client.Close()
			return ErrNoSTARTTLS
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return err
		}
	case TLSNone:
		client, err = smtp.NewClient(conn, t.cfg.Host)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("smtp: unknown TLS mode %q", t.cfg.TLS)
	}
	defer client.Close()

	if t.cfg.Username != "" || t.cfg.Password != "" {
		auth := smtp.PlainAuth("", t.cfg.Username, t.cfg.Password, t.cfg.Host)
		if _, mechs := client.Extension("AUTH"); !strings.Contains(mechs, "PLAIN") && strings.Contains(mechs, "LOGIN") {
			auth = &loginAuth{user: t.cfg.Username, pass: t.cfg.Password, host: t.cfg.Host}
		}
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	if err := client.Mail(e.From.Address); err != nil {
		return err
	}
	if err := client.Rcpt(e.To.Address); err != nil {
		return err
	}
	wc, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return client.Quit()
}

func (t *StdlibTransport) tlsConfig() *tls.Config {
	if t.cfg.TLSConfig != nil {
		c := t.cfg.TLSConfig.Clone()
		if c.ServerName == "" {
			c.ServerName = t.cfg.Host
		}
		return c
	}
	return &tls.Config{
		ServerName: t.cfg.Host,
		MinVersion: tls.VersionTLS12,
	}
}

func buildMIME(e Envelope) ([]byte, error) {
	var buf bytes.Buffer
	from := (&mail.Address{Name: e.From.Name, Address: e.From.Address}).String()
	to := (&mail.Address{Name: e.To.Name, Address: e.To.Address}).String()
	subj := mime.QEncoding.Encode("utf-8", e.Subject)

	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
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

type loginAuth struct{ user, pass, host string }

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, ErrCleartextAuth
	}
	if server.Name != a.host {
		return "", nil, errors.New("smtp: wrong host name")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(fromServer))) {
	case "username:", "username", "user name:":
		return []byte(a.user), nil
	case "password:", "password":
		return []byte(a.pass), nil
	default:
		return nil, fmt.Errorf("smtp: unexpected LOGIN challenge %q", fromServer)
	}
}

// --- (b) Maintained Library Implementation (github.com/wneessen/go-mail) ---

type GoMailTransport struct {
	cfg Config
}

func NewGoMail(cfg Config) (*GoMailTransport, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	return &GoMailTransport{cfg: cfg}, nil
}

func (t *GoMailTransport) Deliver(ctx context.Context, e Envelope) error {
	if err := validateConfig(t.cfg); err != nil {
		return err
	}
	if err := validateEnvelope(e); err != nil {
		return err
	}
	return t.DeliverUnchecked(ctx, e)
}

// DeliverUnchecked delegates directly to go-mail without our pre-flight checks,
// used in tests to observe what go-mail itself accepts or rejects.
func (t *GoMailTransport) DeliverUnchecked(ctx context.Context, e Envelope) error {
	m := gomail.NewMsg()
	if err := m.FromFormat(e.From.Name, e.From.Address); err != nil {
		return err
	}
	if err := m.AddToFormat(e.To.Name, e.To.Address); err != nil {
		return err
	}
	m.Subject(e.Subject)
	msgID := strings.TrimSuffix(strings.TrimPrefix(e.MessageID, "<"), ">")
	m.SetMessageIDWithValue(msgID)
	m.SetBodyString(gomail.TypeTextPlain, e.Text)
	if e.HTML != "" {
		m.AddAlternativeString(gomail.TypeTextHTML, e.HTML)
	}

	timeout := t.cfg.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	opts := []gomail.Option{
		gomail.WithPort(t.cfg.Port),
		gomail.WithTimeout(timeout),
	}
	if t.cfg.TLSConfig != nil {
		c := t.cfg.TLSConfig.Clone()
		if c.ServerName == "" {
			c.ServerName = t.cfg.Host
		}
		opts = append(opts, gomail.WithTLSConfig(c))
	}
	switch t.cfg.TLS {
	case TLSImplicit:
		opts = append(opts, gomail.WithSSL())
	case TLSStartTLS, "":
		opts = append(opts, gomail.WithTLSPolicy(gomail.TLSMandatory))
	case TLSNone:
		opts = append(opts, gomail.WithTLSPolicy(gomail.NoTLS))
	}
	if t.cfg.Username != "" || t.cfg.Password != "" {
		opts = append(opts,
			gomail.WithSMTPAuth(gomail.SMTPAuthPlain),
			gomail.WithUsername(t.cfg.Username),
			gomail.WithPassword(t.cfg.Password),
		)
	}
	client, err := gomail.NewClient(t.cfg.Host, opts...)
	if err != nil {
		return err
	}
	return client.DialAndSendWithContext(ctx, m)
}
