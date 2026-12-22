package smtp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/internal/testtext"
)

type fakeConfig struct {
	host     string
	port     int
	username string
	password cfgx.Secret
	tlsMode  TLSMode
	timeout  time.Duration
}

func (c fakeConfig) MessagesSMTPHost() string           { return c.host }
func (c fakeConfig) MessagesSMTPPort() int              { return c.port }
func (c fakeConfig) MessagesSMTPUsername() string       { return c.username }
func (c fakeConfig) MessagesSMTPPassword() cfgx.Secret  { return c.password }
func (c fakeConfig) MessagesSMTPTLS() TLSMode           { return c.tlsMode }
func (c fakeConfig) MessagesSMTPTimeout() time.Duration { return c.timeout }

func generateSelfSignedTLS(t *testing.T) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		DNSNames:     []string{"localhost", "smtp.example.com"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	tlsCert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}
	serverTLS = &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		MinVersion:   tls.VersionTLS12,
	}
	clientTLS = &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}
	return serverTLS, clientTLS
}

type fakeServerOpts struct {
	mode          TLSMode
	serverTLS     *tls.Config
	omitSTARTTLS  bool
	authMechs     string // e.g. "PLAIN LOGIN" or "LOGIN"
	wantUser      string
	wantPass      string
	authReply     string
	mailReply     string
	rcptReply     string
	dataOpenReply string
	dataDoneReply string
	hangBefore220 time.Duration
}

type receivedMsg struct {
	mailFrom string
	rcptTo   []string
	raw      string
	authMech string
}

type fakeSMTPServer struct {
	port int
	mu   sync.Mutex
	msgs []receivedMsg
}

func (s *fakeSMTPServer) received() []receivedMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]receivedMsg, len(s.msgs))
	copy(out, s.msgs)
	return out
}

func startFakeSMTPServer(t *testing.T, opts fakeServerOpts) *fakeSMTPServer {
	t.Helper()
	var ln net.Listener
	var err error
	if opts.mode == TLSImplicit {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", opts.serverTLS)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	srv := &fakeSMTPServer{port: port}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.handleConn(conn, opts)
		}
	}()
	return srv
}

func (s *fakeSMTPServer) handleConn(conn net.Conn, opts fakeServerOpts) {
	defer conn.Close()
	if opts.hangBefore220 > 0 {
		time.Sleep(opts.hangBefore220)
	}
	r := bufio.NewReader(conn)
	_, _ = io.WriteString(conn, "220 127.0.0.1 ESMTP FakeServer\r\n")

	onTLS := opts.mode == TLSImplicit
	var cur receivedMsg
	authMechs := opts.authMechs
	if authMechs == "" {
		authMechs = "PLAIN LOGIN"
	}

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(trimmed)

		switch {
		case strings.HasPrefix(upper, "EHLO ") || strings.HasPrefix(upper, "HELO "):
			if !onTLS && opts.mode == TLSStartTLS && !opts.omitSTARTTLS {
				_, _ = io.WriteString(conn, "250-127.0.0.1\r\n250-STARTTLS\r\n250 8BITMIME\r\n")
			} else if onTLS {
				_, _ = io.WriteString(conn, fmt.Sprintf("250-127.0.0.1\r\n250-AUTH %s\r\n250 8BITMIME\r\n", authMechs))
			} else {
				_, _ = io.WriteString(conn, "250 127.0.0.1\r\n")
			}

		case upper == "STARTTLS":
			_, _ = io.WriteString(conn, "220 2.0.0 Ready to start TLS\r\n")
			tlsConn := tls.Server(conn, opts.serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
			onTLS = true

		case strings.HasPrefix(upper, "AUTH PLAIN"):
			cur.authMech = "PLAIN"
			if opts.authReply != "" {
				_, _ = io.WriteString(conn, opts.authReply+"\r\n")
				continue
			}
			parts := strings.SplitN(trimmed, " ", 3)
			var b64 string
			if len(parts) == 3 {
				b64 = parts[2]
			} else {
				_, _ = io.WriteString(conn, "334 \r\n")
				resp, err := r.ReadString('\n')
				if err != nil {
					return
				}
				b64 = strings.TrimRight(resp, "\r\n")
			}
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil || string(raw) != "\x00"+opts.wantUser+"\x00"+opts.wantPass {
				_, _ = io.WriteString(conn, "535 5.7.8 Authentication credentials invalid\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "235 2.7.0 Authentication successful\r\n")

		case strings.HasPrefix(upper, "AUTH LOGIN"):
			cur.authMech = "LOGIN"
			if opts.authReply != "" {
				_, _ = io.WriteString(conn, opts.authReply+"\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "334 "+base64.StdEncoding.EncodeToString([]byte("Username:"))+"\r\n")
			uLine, err := r.ReadString('\n')
			if err != nil {
				return
			}
			uBytes, _ := base64.StdEncoding.DecodeString(strings.TrimRight(uLine, "\r\n"))
			_, _ = io.WriteString(conn, "334 "+base64.StdEncoding.EncodeToString([]byte("Password:"))+"\r\n")
			pLine, err := r.ReadString('\n')
			if err != nil {
				return
			}
			pBytes, _ := base64.StdEncoding.DecodeString(strings.TrimRight(pLine, "\r\n"))
			if string(uBytes) != opts.wantUser || string(pBytes) != opts.wantPass {
				_, _ = io.WriteString(conn, "535 5.7.8 Authentication credentials invalid\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "235 2.7.0 Authentication successful\r\n")

		case strings.HasPrefix(upper, "MAIL FROM:"):
			if opts.mailReply != "" {
				_, _ = io.WriteString(conn, opts.mailReply+"\r\n")
				continue
			}
			cur.mailFrom = trimmed[len("MAIL FROM:"):]
			_, _ = io.WriteString(conn, "250 2.1.0 OK\r\n")

		case strings.HasPrefix(upper, "RCPT TO:"):
			if opts.rcptReply != "" {
				_, _ = io.WriteString(conn, opts.rcptReply+"\r\n")
				continue
			}
			cur.rcptTo = append(cur.rcptTo, trimmed[len("RCPT TO:"):])
			_, _ = io.WriteString(conn, "250 2.1.5 OK\r\n")

		case upper == "DATA":
			if opts.dataOpenReply != "" {
				_, _ = io.WriteString(conn, opts.dataOpenReply+"\r\n")
				continue
			}
			_, _ = io.WriteString(conn, "354 End data with <CR><LF>.<CR><LF>\r\n")
			var dataBuf strings.Builder
			for {
				dline, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if dline == ".\r\n" || dline == ".\n" {
					break
				}
				if strings.HasPrefix(dline, "..") {
					dline = dline[1:]
				}
				dataBuf.WriteString(dline)
			}
			if opts.dataDoneReply != "" {
				_, _ = io.WriteString(conn, opts.dataDoneReply+"\r\n")
				continue
			}
			cur.raw = dataBuf.String()
			s.mu.Lock()
			s.msgs = append(s.msgs, cur)
			s.mu.Unlock()
			_, _ = io.WriteString(conn, "250 2.0.0 Queued\r\n")

		case upper == "QUIT":
			_, _ = io.WriteString(conn, "221 2.0.0 Bye\r\n")
			return

		default:
			_, _ = io.WriteString(conn, "250 OK\r\n")
		}
	}
}

func sampleArabicEnvelope() messages.Envelope {
	return messages.Envelope{
		ID:        "0123456789abcdef0123456789abcdef",
		MessageID: "<0123456789abcdef0123456789abcdef@confab.example>",
		Kind:      "confab.talk_accepted",
		From:      messages.Sender{Name: testtext.Arabic("confab conference"), Address: "noreply@confab.example"},
		To:        messages.Recipient{Channel: messages.Email, Name: testtext.Arabic("dr. layla hassan"), Address: "layla@example.com", Locale: "ar"},
		Subject:   testtext.Arabic("your talk is accepted: systems design"),
		Text:      testtext.Arabic("hello dr. layla, your talk is in the program") + ".\n",
		HTML:      "<!doctype html><html lang=\"ar\" dir=\"rtl\"><body><p>" + testtext.Arabic("hello") + " <strong>" + testtext.Arabic("dr. layla") + "</strong>" + testtext.Arabic(", your talk is in the program") + ".</p></body></html>",
		Attempt:   1,
	}
}

func TestDeliverTLSModesAndAuth(t *testing.T) {
	serverTLS, clientTLS := generateSelfSignedTLS(t)

	cases := []struct {
		name      string
		mode      TLSMode
		authMechs string
		user      string
		pass      string
		wantMech  string
	}{
		{
			name:      "starttls_plain_auth",
			mode:      TLSStartTLS,
			authMechs: "PLAIN LOGIN",
			user:      "confab-user",
			pass:      "top-secret-pass-99",
			wantMech:  "PLAIN",
		},
		{
			name:      "starttls_login_auth_fallback",
			mode:      TLSStartTLS,
			authMechs: "LOGIN",
			user:      "confab-user",
			pass:      "top-secret-pass-99",
			wantMech:  "LOGIN",
		},
		{
			name:      "implicit_tls_plain_auth",
			mode:      TLSImplicit,
			authMechs: "PLAIN LOGIN",
			user:      "confab-user",
			pass:      "top-secret-pass-99",
			wantMech:  "PLAIN",
		},
		{
			name:      "none_loopback_no_auth",
			mode:      TLSNone,
			authMechs: "",
			user:      "",
			pass:      "",
			wantMech:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startFakeSMTPServer(t, fakeServerOpts{
				mode:      tc.mode,
				serverTLS: serverTLS,
				authMechs: tc.authMechs,
				wantUser:  tc.user,
				wantPass:  tc.pass,
			})

			cfg := fakeConfig{
				host:     "127.0.0.1",
				port:     srv.port,
				username: tc.user,
				password: cfgx.NewSecret(tc.pass),
				tlsMode:  tc.mode,
				timeout:  5 * time.Second,
			}
			tr, err := New(cfg, WithTLSConfig(clientTLS))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			env := sampleArabicEnvelope()
			if err := tr.Deliver(context.Background(), env); err != nil {
				t.Fatalf("Deliver: %v", err)
			}

			got := srv.received()
			if len(got) != 1 {
				t.Fatalf("received %d messages, want 1", len(got))
			}
			if got[0].authMech != tc.wantMech {
				t.Errorf("authMech = %q, want %q", got[0].authMech, tc.wantMech)
			}

			verifyParsedMessage(t, got[0].raw, env)
		})
	}
}

func verifyParsedMessage(t *testing.T, raw string, env messages.Envelope) {
	t.Helper()
	if !strings.Contains(strings.ToLower(raw), "=?utf-8?q?") {
		t.Errorf("raw message missing RFC 2047 Q-encoded header:\n%s", raw)
	}
	msg, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage: %v", err)
	}
	if got := msg.Header.Get("Message-ID"); got != env.MessageID {
		t.Errorf("Message-ID = %q, want %q", got, env.MessageID)
	}
	dec := new(mime.WordDecoder)
	subj, err := dec.DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || subj != env.Subject {
		t.Errorf("Subject = %q (err=%v), want %q", subj, err, env.Subject)
	}
	fromAddr, err := mail.ParseAddress(msg.Header.Get("From"))
	if err != nil || fromAddr.Name != env.From.Name || fromAddr.Address != env.From.Address {
		t.Errorf("From = %+v (err=%v), want %+v", fromAddr, err, env.From)
	}
	toAddr, err := mail.ParseAddress(msg.Header.Get("To"))
	if err != nil || toAddr.Name != env.To.Name || toAddr.Address != env.To.Address {
		t.Errorf("To = %+v (err=%v), want %+v", toAddr, err, env.To)
	}

	ct, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || ct != "multipart/alternative" {
		t.Fatalf("Content-Type = %q (err=%v), want multipart/alternative", ct, err)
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
	if strings.ReplaceAll(string(b1), "\r\n", "\n") != env.Text {
		t.Errorf("text part = %q, want %q", string(b1), env.Text)
	}

	p2, err := mr.NextPart()
	if err != nil {
		t.Fatalf("part 2: %v", err)
	}
	b2, err := io.ReadAll(quotedprintable.NewReader(p2))
	if err != nil {
		t.Fatalf("read part 2: %v", err)
	}
	if string(b2) != env.HTML {
		t.Errorf("html part = %q, want %q", string(b2), env.HTML)
	}
}

func TestCleartextRefusal(t *testing.T) {
	cases := []struct {
		name string
		cfg  fakeConfig
		ok   bool
	}{
		{
			name: "non_loopback_domain_refused",
			cfg:  fakeConfig{host: "smtp.example.com", port: 25, tlsMode: TLSNone},
			ok:   false,
		},
		{
			name: "non_loopback_ip_refused",
			cfg:  fakeConfig{host: "192.0.2.10", port: 25, tlsMode: TLSNone},
			ok:   false,
		},
		{
			name: "loopback_with_username_refused",
			cfg:  fakeConfig{host: "127.0.0.1", port: 1025, username: "user", tlsMode: TLSNone},
			ok:   false,
		},
		{
			name: "loopback_with_password_refused",
			cfg:  fakeConfig{host: "localhost", port: 1025, password: cfgx.NewSecret("super-secret"), tlsMode: TLSNone},
			ok:   false,
		},
		{
			name: "loopback_127_0_0_2_allowed_without_creds",
			cfg:  fakeConfig{host: "127.0.0.2", port: 1025, tlsMode: TLSNone},
			ok:   true,
		},
		{
			name: "loopback_ipv6_allowed_without_creds",
			cfg:  fakeConfig{host: "::1", port: 1025, tlsMode: TLSNone},
			ok:   true,
		},
		{
			name: "localhost_allowed_without_creds",
			cfg:  fakeConfig{host: "LOCALHOST", port: 1025, tlsMode: TLSNone},
			ok:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if tc.ok && err != nil {
				t.Errorf("New(%s) unexpected error: %v", tc.name, err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatalf("New(%s) succeeded, want error", tc.name)
				}
				if tc.cfg.password.IsSet() && strings.Contains(err.Error(), tc.cfg.password.Reveal()) {
					t.Errorf("error leaked password: %v", err)
				}
			}
		})
	}

	// Verify our custom plainAuth and loginAuth also refuse !server.TLS directly even on 127.0.0.1.
	t.Run("auth_mechanisms_refuse_non_tls_on_loopback", func(t *testing.T) {
		pa := &plainAuth{user: "u", pass: "secret-pass", host: "127.0.0.1"}
		if _, _, err := pa.Start(&smtp.ServerInfo{Name: "127.0.0.1", TLS: false}); err == nil {
			t.Errorf("plainAuth allowed non-TLS on 127.0.0.1")
		}
		la := &loginAuth{user: "u", pass: "secret-pass", host: "127.0.0.1"}
		if _, _, err := la.Start(&smtp.ServerInfo{Name: "127.0.0.1", TLS: false}); err == nil {
			t.Errorf("loginAuth allowed non-TLS on 127.0.0.1")
		}
	})
}

func TestHeaderInjectionRefusal(t *testing.T) {
	srv := startFakeSMTPServer(t, fakeServerOpts{mode: TLSNone})
	tr, err := New(fakeConfig{host: "127.0.0.1", port: srv.port, tlsMode: TLSNone})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		mutate func(*messages.Envelope)
		want   error
	}{
		{
			name:   "CRLF_in_From_Name",
			mutate: func(e *messages.Envelope) { e.From.Name = "Confab\r\nBcc: eve@example.com" },
			want:   messages.ErrControlChar,
		},
		{
			name:   "LF_in_To_Name",
			mutate: func(e *messages.Envelope) { e.To.Name = testtext.Arabic("dr. layla") + "\nBcc: eve@example.com" },
			want:   messages.ErrControlChar,
		},
		{
			name:   "CR_in_Subject",
			mutate: func(e *messages.Envelope) { e.Subject = testtext.Arabic("accepted") + "\rBcc: eve@example.com" },
			want:   messages.ErrControlChar,
		},
		{
			name:   "DEL_in_Subject",
			mutate: func(e *messages.Envelope) { e.Subject = "Hello\x7fWorld" },
			want:   messages.ErrControlChar,
		},
		{
			name:   "CRLF_in_MessageID",
			mutate: func(e *messages.Envelope) { e.MessageID = "<id@confab.example>\r\nBcc: eve@example.com" },
			want:   messages.ErrControlChar,
		},
		{
			name:   "NonBare_From_Address",
			mutate: func(e *messages.Envelope) { e.From.Address = "Confab <noreply@confab.example>" },
			want:   messages.ErrInvalidAddress,
		},
		{
			name:   "NonBare_To_Address",
			mutate: func(e *messages.Envelope) { e.To.Address = "<layla@example.com>" },
			want:   messages.ErrInvalidAddress,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := sampleArabicEnvelope()
			tc.mutate(&env)
			err := tr.Deliver(context.Background(), env)
			if err == nil {
				t.Fatalf("Deliver(%s) succeeded, want error", tc.name)
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("Deliver(%s) err = %v, want %v", tc.name, err, tc.want)
			}
			if !messages.IsPermanent(err) {
				t.Errorf("Deliver(%s) err should be Permanent", tc.name)
			}
		})
	}
	if len(srv.received()) != 0 {
		t.Errorf("server received %d messages, want 0", len(srv.received()))
	}
}

func TestErrorMappingAndNoSecretOrBodyLeak(t *testing.T) {
	serverTLS, clientTLS := generateSelfSignedTLS(t)
	const (
		secretPass = "MyUltraSecretPassword!42"
		secretBody = "UniqueBodyToken_987654321_NeverLeakMe"
	)

	cases := []struct {
		name              string
		opts              fakeServerOpts
		user              string
		pass              string
		wantPermanent     bool
		wantUndeliverable bool
	}{
		{
			name:              "rcpt_550_undeliverable",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, rcptReply: "550 5.1.1 <layla@example.com>: Recipient address rejected: User unknown (" + secretBody + ")"},
			wantPermanent:     true,
			wantUndeliverable: true,
		},
		{
			name:              "rcpt_551_undeliverable",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, rcptReply: "551 5.1.6 User not local"},
			wantPermanent:     true,
			wantUndeliverable: true,
		},
		{
			name:              "rcpt_553_undeliverable",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, rcptReply: "553 5.1.3 Mailbox name not allowed"},
			wantPermanent:     true,
			wantUndeliverable: true,
		},
		{
			name:              "rcpt_552_other_5xx_permanent_not_undeliverable",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, rcptReply: "552 5.2.2 Mailbox full"},
			wantPermanent:     true,
			wantUndeliverable: false,
		},
		{
			name:              "data_554_permanent_not_undeliverable",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, dataDoneReply: "554 5.7.1 Message rejected: " + secretBody},
			wantPermanent:     true,
			wantUndeliverable: false,
		},
		{
			name:              "auth_535_permanent",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, wantUser: "user", wantPass: "other-pass"},
			user:              "user",
			pass:              secretPass,
			wantPermanent:     true,
			wantUndeliverable: false,
		},
		{
			name:              "missing_starttls_permanent",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, omitSTARTTLS: true},
			wantPermanent:     true,
			wantUndeliverable: false,
		},
		{
			name:              "rcpt_421_temporary",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, rcptReply: "421 4.7.0 Service unavailable"},
			wantPermanent:     false,
			wantUndeliverable: false,
		},
		{
			name:              "rcpt_450_temporary",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, rcptReply: "450 4.2.0 Mailbox temporarily unavailable"},
			wantPermanent:     false,
			wantUndeliverable: false,
		},
		{
			name:              "data_451_temporary",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, dataDoneReply: "451 4.3.0 Local error in processing"},
			wantPermanent:     false,
			wantUndeliverable: false,
		},
		{
			name:              "mail_452_temporary",
			opts:              fakeServerOpts{mode: TLSStartTLS, serverTLS: serverTLS, mailReply: "452 4.3.1 Insufficient system storage"},
			wantPermanent:     false,
			wantUndeliverable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startFakeSMTPServer(t, tc.opts)
			tr, err := New(fakeConfig{
				host:     "127.0.0.1",
				port:     srv.port,
				username: tc.user,
				password: cfgx.NewSecret(tc.pass),
				tlsMode:  TLSStartTLS,
				timeout:  5 * time.Second,
			}, WithTLSConfig(clientTLS))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			env := sampleArabicEnvelope()
			env.Text = secretBody
			env.HTML = "<p>" + secretBody + "</p>"

			err = tr.Deliver(context.Background(), env)
			if err == nil {
				t.Fatalf("Deliver(%s) succeeded, want error", tc.name)
			}
			if got := messages.IsPermanent(err); got != tc.wantPermanent {
				t.Errorf("IsPermanent(%v) = %v, want %v", err, got, tc.wantPermanent)
			}
			if got := messages.IsUndeliverable(err); got != tc.wantUndeliverable {
				t.Errorf("IsUndeliverable(%v) = %v, want %v", err, got, tc.wantUndeliverable)
			}
			if strings.Contains(err.Error(), secretPass) {
				t.Errorf("error string leaked password: %q", err.Error())
			}
			if strings.Contains(err.Error(), secretBody) {
				t.Errorf("error string leaked message body: %q", err.Error())
			}
		})
	}
}

func TestPerAttemptDeadlineAndNetworkError(t *testing.T) {
	// 1. Context deadline expires while server hangs -> temporary error.
	srv := startFakeSMTPServer(t, fakeServerOpts{
		mode:          TLSNone,
		hangBefore220: 300 * time.Millisecond,
	})
	tr, err := New(fakeConfig{
		host:    "127.0.0.1",
		port:    srv.port,
		tlsMode: TLSNone,
		timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err = tr.Deliver(ctx, sampleArabicEnvelope())
	if err == nil {
		t.Fatal("expected deadline exceeded error, got nil")
	}
	if messages.IsPermanent(err) || messages.IsUndeliverable(err) {
		t.Errorf("timeout error should be temporary, got permanent=%v: %v", messages.IsPermanent(err), err)
	}

	// 2. Dial refusal to closed port -> temporary error.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	closedPort, _ := strconv.Atoi(portStr)
	_ = ln.Close()

	trClosed, err := New(fakeConfig{
		host:    "127.0.0.1",
		port:    closedPort,
		tlsMode: TLSNone,
		timeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	err = trClosed.Deliver(context.Background(), sampleArabicEnvelope())
	if err == nil {
		t.Fatal("expected dial error to closed port, got nil")
	}
	if messages.IsPermanent(err) || messages.IsUndeliverable(err) {
		t.Errorf("network error should be temporary, got permanent=%v: %v", messages.IsPermanent(err), err)
	}
}

func TestDeliverToMailpit(t *testing.T) {
	const (
		mailpitSMTPPort = 1025
		mailpitHTTPBase = "http://127.0.0.1:8025"
	)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(mailpitHTTPBase + "/api/v1/messages")
	if err != nil {
		t.Skipf("Mailpit not running at %s: %v", mailpitHTTPBase, err)
	}
	_ = resp.Body.Close()

	tr, err := New(fakeConfig{
		host:    "127.0.0.1",
		port:    mailpitSMTPPort,
		tlsMode: TLSNone,
		timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env := sampleArabicEnvelope()
	env.MessageID = fmt.Sprintf("<m3-smtp-%d@confab.example>", time.Now().UnixNano())
	if err := tr.Deliver(context.Background(), env); err != nil {
		t.Fatalf("Deliver to Mailpit: %v", err)
	}

	listResp, err := client.Get(mailpitHTTPBase + "/api/v1/messages")
	if err != nil {
		t.Fatalf("GET /api/v1/messages: %v", err)
	}
	defer listResp.Body.Close()

	var list struct {
		Messages []struct {
			ID        string `json:"ID"`
			MessageID string `json:"MessageID"`
			Subject   string `json:"Subject"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&list); err != nil {
		t.Fatalf("decode list: %v", err)
	}

	wantBare := strings.TrimSuffix(strings.TrimPrefix(env.MessageID, "<"), ">")
	var found bool
	for _, m := range list.Messages {
		gotBare := strings.TrimSuffix(strings.TrimPrefix(m.MessageID, "<"), ">")
		if gotBare == wantBare {
			found = true
			if m.Subject != env.Subject {
				t.Errorf("Mailpit Subject = %q, want %q", m.Subject, env.Subject)
			}
			break
		}
	}
	if !found {
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(list.Messages)
		t.Fatalf("Message-ID %q not found in Mailpit (%s)", env.MessageID, buf.String())
	}
}
