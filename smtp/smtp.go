// Package smtp delivers rendered Email messages.Envelope values over SMTP
// using the Go standard library (net/smtp, crypto/tls) and the shared
// internal/rfc5322 serializer (§5.2.1, §8, D12, D19, ADR 0002).
package smtp // import "github.com/epistemer/messages/smtp"

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/internal/rfc5322"
)

// TLSMode selects the transport encryption mode for SMTP connections.
type TLSMode string

const (
	TLSStartTLS TLSMode = "starttls" // Connect and upgrade with STARTTLS (default; fails permanently if server omits STARTTLS).
	TLSImplicit TLSMode = "implicit" // Connect over implicit TLS (SMTPS, typically port 465).
	TLSNone     TLSMode = "none"     // Cleartext; allowed only to a loopback host and only with empty credentials.
)

// Config is the getter interface read by the SMTP transport (§8).
type Config interface {
	MessagesSMTPHost() string
	MessagesSMTPPort() int
	MessagesSMTPUsername() string
	MessagesSMTPPassword() cfgx.Secret
	MessagesSMTPTLS() TLSMode
	MessagesSMTPTimeout() time.Duration
}

type options struct {
	tlsConfig *tls.Config
}

// Option configures an SMTP Transport.
type Option func(*options)

// WithTLSConfig overrides the base *tls.Config (used in tests for custom RootCAs; ServerName defaults to Host).
func WithTLSConfig(c *tls.Config) Option {
	return func(o *options) {
		o.tlsConfig = c
	}
}

// Transport delivers Email envelopes over SMTP using the standard library (ADR 0002).
type Transport struct {
	cfg       Config
	tlsConfig *tls.Config
}

// New validates cfg (refusing non-loopback TLSNone or credentials with TLSNone) and returns an SMTP Transport.
func New(cfg Config, opts ...Option) (*Transport, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return &Transport{
		cfg:       cfg,
		tlsConfig: o.tlsConfig,
	}, nil
}

// Deliver serializes e as RFC 5322 (text/plain or multipart/alternative with quoted-printable UTF-8 parts and
// RFC 2047 headers) and sends it over SMTP, mapping 550/551/553 recipient rejections to messages.Undeliverable,
// other 5xx/auth/STARTTLS failures to messages.Permanent, and 4xx/network errors to temporary errors.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error {
	if err := validateConfig(t.cfg); err != nil {
		return messages.Permanent(err)
	}
	msg, err := rfc5322.Build(e, time.Now())
	if err != nil {
		return messages.Permanent(err)
	}

	host := t.cfg.MessagesSMTPHost()
	port := t.cfg.MessagesSMTPPort()
	mode := t.cfg.MessagesSMTPTLS()
	if mode == "" {
		mode = TLSStartTLS
	}

	timeout := t.cfg.MessagesSMTPTimeout()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	tlsCfg := t.buildTLSConfig(host)
	var client *smtp.Client
	switch mode {
	case TLSImplicit:
		tlsConn := tls.Client(conn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		client, err = smtp.NewClient(tlsConn, host)
		if err != nil {
			return classifySMTPError("connect", err)
		}
	case TLSStartTLS:
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			return classifySMTPError("connect", err)
		}
		if ok, _ := client.Extension("STARTTLS"); !ok {
			_ = client.Close()
			return messages.Permanent(errors.New("smtp: server does not advertise STARTTLS"))
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return classifySMTPError("starttls", err)
		}
	case TLSNone:
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			return classifySMTPError("connect", err)
		}
	default:
		return messages.Permanent(fmt.Errorf("smtp: unknown TLS mode %q", mode))
	}
	defer client.Close()

	user := t.cfg.MessagesSMTPUsername()
	passSecret := t.cfg.MessagesSMTPPassword()
	if user != "" || passSecret.IsSet() {
		pass := passSecret.Reveal()
		var auth smtp.Auth = &plainAuth{user: user, pass: pass, host: host}
		if ok, mechs := client.Extension("AUTH"); ok && !hasAuthMech(mechs, "PLAIN") && hasAuthMech(mechs, "LOGIN") {
			auth = &loginAuth{user: user, pass: pass, host: host}
		}
		if err := client.Auth(auth); err != nil {
			return classifyAuthError(err)
		}
	}

	if err := client.Mail(e.From.Address); err != nil {
		return classifySMTPError("mail", err)
	}
	if err := client.Rcpt(e.To.Address); err != nil {
		return classifyRcptError(err)
	}
	wc, err := client.Data()
	if err != nil {
		return classifySMTPError("data", err)
	}
	if _, err := wc.Write(msg); err != nil {
		_ = wc.Close()
		return classifySMTPError("data_write", err)
	}
	if err := wc.Close(); err != nil {
		return classifySMTPError("data_close", err)
	}
	_ = client.Quit()
	return nil
}

func (t *Transport) buildTLSConfig(host string) *tls.Config {
	if t.tlsConfig != nil {
		c := t.tlsConfig.Clone()
		if c.ServerName == "" {
			c.ServerName = host
		}
		if c.MinVersion == 0 {
			c.MinVersion = tls.VersionTLS12
		}
		return c
	}
	return &tls.Config{
		ServerName: host,
		MinVersion: tls.VersionTLS12,
	}
}

func validateConfig(cfg Config) error {
	if cfg == nil {
		return errors.New("smtp: nil Config")
	}
	host := cfg.MessagesSMTPHost()
	if host == "" {
		return errors.New("smtp: empty host")
	}
	port := cfg.MessagesSMTPPort()
	if port < 1 || port > 65535 {
		return fmt.Errorf("smtp: invalid port %d", port)
	}
	mode := cfg.MessagesSMTPTLS()
	if mode == "" {
		mode = TLSStartTLS
	}
	switch mode {
	case TLSStartTLS, TLSImplicit:
	case TLSNone:
		if !isLoopbackHost(host) {
			return fmt.Errorf("smtp: cleartext (tls: none) refused for non-loopback host %q", host)
		}
		if cfg.MessagesSMTPUsername() != "" || cfg.MessagesSMTPPassword().IsSet() {
			return errors.New("smtp: refusing to send credentials over cleartext (tls: none)")
		}
	default:
		return fmt.Errorf("smtp: unknown TLS mode %q", mode)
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

func hasAuthMech(mechs, want string) bool {
	for _, m := range strings.Fields(mechs) {
		if strings.EqualFold(m, want) {
			return true
		}
	}
	return false
}

// plainAuth implements SASL PLAIN (RFC 4616) while strictly requiring an
// active TLS connection even on loopback hosts (unlike stdlib smtp.PlainAuth).
type plainAuth struct {
	user string
	pass string
	host string
}

func (a *plainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("smtp: refusing to send credentials over unencrypted connection")
	}
	if server.Name != a.host {
		return "", nil, errors.New("smtp: wrong host name")
	}
	resp := []byte("\x00" + a.user + "\x00" + a.pass)
	return "PLAIN", resp, nil
}

func (a *plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("smtp: unexpected server challenge during PLAIN auth")
	}
	return nil, nil
}

// loginAuth implements SASL LOGIN while strictly requiring an active TLS
// connection even on loopback hosts.
type loginAuth struct {
	user string
	pass string
	host string
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("smtp: refusing to send credentials over unencrypted connection")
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
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.HasPrefix(prompt, "username"), strings.HasPrefix(prompt, "user name"):
		return []byte(a.user), nil
	case strings.HasPrefix(prompt, "password"):
		return []byte(a.pass), nil
	default:
		return nil, errors.New("smtp: unexpected server challenge during LOGIN auth")
	}
}

func classifyAuthError(err error) error {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		if tpErr.Code >= 400 && tpErr.Code < 500 {
			return fmt.Errorf("smtp auth: %d", tpErr.Code)
		}
		return messages.Permanent(fmt.Errorf("smtp auth: %d", tpErr.Code))
	}
	// If it's a local pre-flight refusal (such as unencrypted connection or wrong host)
	// or unexpected challenge, treat as Permanent without leaking credentials.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return err
	}
	return messages.Permanent(errors.New("smtp auth failed"))
}

func classifyRcptError(err error) error {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		switch tpErr.Code {
		case 550, 551, 553:
			return messages.Undeliverable(fmt.Errorf("smtp rcpt: %d", tpErr.Code))
		}
		if tpErr.Code >= 500 && tpErr.Code < 600 {
			return messages.Permanent(fmt.Errorf("smtp rcpt: %d", tpErr.Code))
		}
		if tpErr.Code >= 400 && tpErr.Code < 500 {
			return fmt.Errorf("smtp rcpt: %d", tpErr.Code)
		}
	}
	return err
}

func classifySMTPError(stage string, err error) error {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		if tpErr.Code >= 500 && tpErr.Code < 600 {
			return messages.Permanent(fmt.Errorf("smtp %s: %d", stage, tpErr.Code))
		}
		if tpErr.Code >= 400 && tpErr.Code < 500 {
			return fmt.Errorf("smtp %s: %d", stage, tpErr.Code)
		}
	}
	return err
}
