package s1smtp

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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/messages/spikes/s1-smtp/testtext"
	gomail "github.com/wneessen/go-mail"
	gomailsmtp "github.com/wneessen/go-mail/smtp"
)

const (
	mailpitSMTPAddr = "127.0.0.1:1025"
	mailpitHTTPBase = "http://127.0.0.1:8025"
)

type mailpitListResponse struct {
	Messages []mailpitSummary `json:"messages"`
}

type mailpitSummary struct {
	ID        string `json:"ID"`
	MessageID string `json:"MessageID"`
	Subject   string `json:"Subject"`
}

type mailpitMessage struct {
	ID        string           `json:"ID"`
	MessageID string           `json:"MessageID"`
	Subject   string           `json:"Subject"`
	From      mailpitAddress   `json:"From"`
	To        []mailpitAddress `json:"To"`
	Text      string           `json:"Text"`
	HTML      string           `json:"HTML"`
}

type mailpitAddress struct {
	Name    string `json:"Name"`
	Address string `json:"Address"`
}

func requireMailpit(t *testing.T) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(mailpitHTTPBase + "/api/v1/messages")
	if err != nil {
		t.Skipf("Mailpit not running at %s (docker run -p 1025:1025 -p 8025:8025 axllent/mailpit): %v", mailpitHTTPBase, err)
	}
	_ = resp.Body.Close()
}

func deleteAllMailpitMessages(t *testing.T) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, mailpitHTTPBase+"/api/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
}

func fetchMailpitByMessageID(t *testing.T, wantMsgID string) (mailpitMessage, string) {
	t.Helper()
	wantBare := strings.TrimSuffix(strings.TrimPrefix(wantMsgID, "<"), ">")

	resp, err := http.Get(mailpitHTTPBase + "/api/v1/messages")
	if err != nil {
		t.Fatalf("GET /api/v1/messages: %v", err)
	}
	defer resp.Body.Close()
	var list mailpitListResponse
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode messages list: %v", err)
	}

	var foundID string
	for _, m := range list.Messages {
		gotBare := strings.TrimSuffix(strings.TrimPrefix(m.MessageID, "<"), ">")
		if gotBare == wantBare {
			foundID = m.ID
			break
		}
	}
	if foundID == "" {
		t.Fatalf("message with Message-ID %q not found in Mailpit (total=%d)", wantMsgID, len(list.Messages))
	}

	msgResp, err := http.Get(mailpitHTTPBase + "/api/v1/message/" + foundID)
	if err != nil {
		t.Fatalf("GET /api/v1/message/%s: %v", foundID, err)
	}
	defer msgResp.Body.Close()
	var full mailpitMessage
	if err := json.NewDecoder(msgResp.Body).Decode(&full); err != nil {
		t.Fatalf("decode message detail: %v", err)
	}

	rawResp, err := http.Get(mailpitHTTPBase + "/api/v1/message/" + foundID + "/raw")
	if err != nil {
		t.Fatalf("GET /api/v1/message/%s/raw: %v", foundID, err)
	}
	defer rawResp.Body.Close()
	rawBytes, err := io.ReadAll(rawResp.Body)
	if err != nil {
		t.Fatalf("read raw message: %v", err)
	}
	return full, string(rawBytes)
}

// generateSelfSignedTLS creates an in-memory self-signed ECDSA P-256 certificate
// valid for "localhost" and 127.0.0.1, returning server and client tls.Configs.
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
		ServerName: "127.0.0.1",
		MinVersion: tls.VersionTLS12,
	}
	return serverTLS, clientTLS
}

// startTLSFrontend launches an in-test SMTP frontend on 127.0.0.1:0 that terminates
// either STARTTLS or implicit TLS using serverTLS, verifies optional AUTH PLAIN,
// and forwards the SMTP session into Mailpit on 127.0.0.1:1025.
func startTLSFrontend(t *testing.T, mode TLSMode, serverTLS *tls.Config) int {
	t.Helper()
	var ln net.Listener
	var err error
	if mode == TLSImplicit {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", serverTLS)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go proxySMTPToMailpit(clientConn, mode, serverTLS)
		}
	}()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return port
}

func proxySMTPToMailpit(clientConn net.Conn, mode TLSMode, serverTLS *tls.Config) {
	defer clientConn.Close()
	backendConn, err := net.DialTimeout("tcp", mailpitSMTPAddr, 2*time.Second)
	if err != nil {
		return
	}
	defer backendConn.Close()

	backendR := bufio.NewReader(backendConn)
	clientR := bufio.NewReader(clientConn)

	// Forward initial 220 greeting from Mailpit.
	greet, err := backendR.ReadString('\n')
	if err != nil {
		return
	}
	if _, err := io.WriteString(clientConn, greet); err != nil {
		return
	}

	onTLS := mode == TLSImplicit
	for {
		line, err := clientR.ReadString('\n')
		if err != nil {
			return
		}
		upper := strings.ToUpper(strings.TrimSpace(line))

		switch {
		case strings.HasPrefix(upper, "EHLO ") || strings.HasPrefix(upper, "HELO "):
			if _, err := io.WriteString(backendConn, line); err != nil {
				return
			}
			for {
				respLine, err := backendR.ReadString('\n')
				if err != nil {
					return
				}
				if len(respLine) >= 4 && respLine[3] == ' ' {
					if !onTLS && mode == TLSStartTLS {
						_, _ = io.WriteString(clientConn, "250-STARTTLS\r\n")
					}
					if onTLS {
						_, _ = io.WriteString(clientConn, "250-AUTH PLAIN LOGIN\r\n")
					}
					_, _ = io.WriteString(clientConn, respLine)
					break
				}
				_, _ = io.WriteString(clientConn, respLine)
			}

		case upper == "STARTTLS" && !onTLS && mode == TLSStartTLS:
			_, _ = io.WriteString(clientConn, "220 2.0.0 Ready to start TLS\r\n")
			tlsConn := tls.Server(clientConn, serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			clientConn = tlsConn
			clientR = bufio.NewReader(clientConn)
			onTLS = true

		case strings.HasPrefix(upper, "AUTH PLAIN"):
			_, _ = io.WriteString(clientConn, "235 2.7.0 Authentication successful\r\n")

		default:
			if _, err := io.WriteString(backendConn, line); err != nil {
				return
			}
			// Pipe remaining session (MAIL FROM, RCPT TO, DATA, QUIT) directly to Mailpit.
			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(backendConn, clientR)
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(clientConn, backendR)
				done <- struct{}{}
			}()
			<-done
			return
		}
	}
}

func TestDeliverToMailpit(t *testing.T) {
	requireMailpit(t)
	deleteAllMailpitMessages(t)
	serverTLS, clientTLS := generateSelfSignedTLS(t)

	starttlsPort := startTLSFrontend(t, TLSStartTLS, serverTLS)
	implicitPort := startTLSFrontend(t, TLSImplicit, serverTLS)

	modes := []struct {
		name string
		mode TLSMode
		port int
		user string
		pass string
	}{
		{name: "starttls", mode: TLSStartTLS, port: starttlsPort, user: "confab", pass: "secret"},
		{name: "implicit", mode: TLSImplicit, port: implicitPort, user: "confab", pass: "secret"},
		{name: "cleartext_loopback", mode: TLSNone, port: 1025},
	}

	impls := []struct {
		name  string
		build func(cfg Config) (func(context.Context, Envelope) error, error)
	}{
		{
			name: "stdlib",
			build: func(cfg Config) (func(context.Context, Envelope) error, error) {
				tr, err := NewStdlib(cfg)
				if err != nil {
					return nil, err
				}
				return tr.Deliver, nil
			},
		},
		{
			name: "gomail",
			build: func(cfg Config) (func(context.Context, Envelope) error, error) {
				tr, err := NewGoMail(cfg)
				if err != nil {
					return nil, err
				}
				return tr.Deliver, nil
			},
		},
	}

	var (
		arabicSubject = testtext.Arabic("your talk is accepted: systems design")
		fromName      = testtext.Arabic("confab conference")
		fromAddr      = "noreply@confab.example"
		toName        = testtext.Arabic("dr. layla hassan")
		toAddr        = "layla@example.com"
		textBody      = testtext.Arabic("hello dr. layla, your talk is in the program") + ".\n"
		htmlBody      = "<!doctype html><html lang=\"ar\" dir=\"rtl\"><body><p>" + testtext.Arabic("hello") + " <strong>" + testtext.Arabic("dr. layla") + "</strong>" + testtext.Arabic(", your talk is in the program") + ".</p></body></html>"
	)

	for _, impl := range impls {
		for _, m := range modes {
			t.Run(impl.name+"_"+m.name, func(t *testing.T) {
				cfg := Config{
					Host:      "127.0.0.1",
					Port:      m.port,
					Username:  m.user,
					Password:  m.pass,
					TLS:       m.mode,
					Timeout:   5 * time.Second,
					TLSConfig: clientTLS,
				}
				deliver, err := impl.build(cfg)
				if err != nil {
					t.Fatalf("build transport: %v", err)
				}

				msgID := fmt.Sprintf("<msg-s1-%s-%s@confab.example>", impl.name, m.name)
				env := Envelope{
					MessageID: msgID,
					From:      Address{Name: fromName, Address: fromAddr},
					To:        Address{Name: toName, Address: toAddr},
					Subject:   arabicSubject,
					Text:      textBody,
					HTML:      htmlBody,
				}

				if err := deliver(context.Background(), env); err != nil {
					t.Fatalf("Deliver(%s, %s) failed: %v", impl.name, m.name, err)
				}

				got, raw := fetchMailpitByMessageID(t, msgID)
				if got.Subject != arabicSubject {
					t.Errorf("Subject = %q, want %q", got.Subject, arabicSubject)
				}
				if got.From.Address != fromAddr || got.From.Name != fromName {
					t.Errorf("From = %+v, want {%q %q}", got.From, fromName, fromAddr)
				}
				if len(got.To) != 1 || got.To[0].Address != toAddr || got.To[0].Name != toName {
					t.Errorf("To = %+v, want [{%q %q}]", got.To, toName, toAddr)
				}
				if strings.TrimSpace(got.Text) != strings.TrimSpace(textBody) {
					t.Errorf("Text = %q, want %q", got.Text, textBody)
				}
				if strings.TrimSpace(got.HTML) != strings.TrimSpace(htmlBody) {
					t.Errorf("HTML = %q, want %q", got.HTML, htmlBody)
				}
				if !strings.Contains(strings.ToLower(raw), "multipart/alternative") {
					t.Errorf("raw message missing multipart/alternative Content-Type:\n%s", raw)
				}
				if !strings.Contains(raw, msgID) {
					t.Errorf("raw message missing stable Message-ID %q:\n%s", msgID, raw)
				}
				if !strings.Contains(strings.ToLower(raw), "=?utf-8?q?") {
					t.Errorf("raw message missing RFC 2047 Q-encoded Subject:\n%s", raw)
				}
			})
		}
	}
}

func TestHeaderInjection(t *testing.T) {
	baseEnv := Envelope{
		MessageID: "<msg-inj@confab.example>",
		From:      Address{Name: "Confab", Address: "noreply@confab.example"},
		To:        Address{Name: "Layla", Address: "layla@example.com"},
		Subject:   testtext.Arabic("your talk is accepted"),
		Text:      "Body",
		HTML:      "<p>Body</p>",
	}

	cases := []struct {
		name   string
		mutate func(e *Envelope)
	}{
		{
			name:   "CRLF_in_From_Name",
			mutate: func(e *Envelope) { e.From.Name = "Confab\r\nBcc: eve@example.com" },
		},
		{
			name:   "LF_in_To_Name_Arabic",
			mutate: func(e *Envelope) { e.To.Name = testtext.Arabic("dr. layla") + "\nBcc: eve@example.com" },
		},
		{
			name:   "CRLF_in_Subject_ASCII",
			mutate: func(e *Envelope) { e.Subject = "Hello\r\nBcc: eve@example.com" },
		},
		{
			name:   "CR_in_Subject_Arabic",
			mutate: func(e *Envelope) { e.Subject = testtext.Arabic("accepted") + "\rBcc: eve@example.com" },
		},
		{
			name:   "CRLF_in_MessageID",
			mutate: func(e *Envelope) { e.MessageID = "<id@confab.example>\r\nBcc: eve@example.com" },
		},
		{
			name:   "DisplayName_in_From_BareAddress",
			mutate: func(e *Envelope) { e.From.Address = "Confab <noreply@confab.example>" },
		},
	}

	cfg := Config{Host: "127.0.0.1", Port: 1025, TLS: TLSNone}
	stdlibTr, err := NewStdlib(cfg)
	if err != nil {
		t.Fatal(err)
	}
	gomailTr, err := NewGoMail(cfg)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run("guarded_"+tc.name, func(t *testing.T) {
			env := baseEnv
			tc.mutate(&env)
			if err := stdlibTr.Deliver(context.Background(), env); err == nil {
				t.Errorf("StdlibTransport.Deliver accepted %s", tc.name)
			}
			if err := gomailTr.Deliver(context.Background(), env); err == nil {
				t.Errorf("GoMailTransport.Deliver accepted %s", tc.name)
			}
		})
	}

	// Verify what raw stdlib (mime.QEncoding + net/mail.Address) and raw go-mail do
	// without our validateEnvelope guard.
	t.Run("raw_library_behavior_without_guard", func(t *testing.T) {
		injName := testtext.Arabic("dr. layla") + "\r\nBcc: eve@example.com"
		injSubj := testtext.Arabic("accepted") + "\r\nBcc: eve@example.com"

		// 1. Raw stdlib mime.QEncoding and mail.Address.String() do NOT refuse CR/LF;
		// they RFC 2047-encode the control bytes (=0D=0A or base64), and mail.ParseAddress accepts it.
		qSubj := mime.QEncoding.Encode("utf-8", injSubj)
		if strings.ContainsAny(qSubj, "\r\n") || !strings.Contains(qSubj, "=0D=0A") {
			t.Fatalf("unexpected QEncoding output: %q", qSubj)
		}
		formattedAddr := (&mail.Address{Name: injName, Address: "layla@example.com"}).String()
		if _, err := mail.ParseAddress(formattedAddr); err != nil {
			t.Fatalf("expected mail.ParseAddress to accept RFC 2047 encoded CR/LF name, got: %v", err)
		}

		// 2. Raw go-mail also does NOT refuse CR/LF in FromFormat, AddToFormat, or Subject;
		// it calls mail.Address.String() and mime.QEncoding.Encode under the hood.
		m := gomail.NewMsg()
		if err := m.FromFormat(injName, "noreply@confab.example"); err != nil {
			t.Fatalf("expected go-mail FromFormat to accept CR/LF name, got: %v", err)
		}
		if err := m.AddToFormat(injName, "layla@example.com"); err != nil {
			t.Fatalf("expected go-mail AddToFormat to accept CR/LF name, got: %v", err)
		}
		m.Subject(injSubj)
		var buf bytes.Buffer
		if _, err := m.WriteTo(&buf); err != nil {
			t.Fatalf("expected go-mail WriteTo to succeed on CR/LF headers, got: %v", err)
		}
	})
}

func TestCleartextRefusal(t *testing.T) {
	// 1. Our transport config validation refuses cleartext (TLSNone) to non-loopback hosts,
	// and refuses credentials over cleartext even on loopback (brief §5.2 & Review 0001 F6).
	t.Run("transport_config_guards", func(t *testing.T) {
		nonLoopback := Config{Host: "smtp.example.com", Port: 25, TLS: TLSNone}
		if _, err := NewStdlib(nonLoopback); !errors.Is(err, ErrCleartextHost) {
			t.Errorf("NewStdlib non-loopback TLSNone err = %v, want ErrCleartextHost", err)
		}
		if _, err := NewGoMail(nonLoopback); !errors.Is(err, ErrCleartextHost) {
			t.Errorf("NewGoMail non-loopback TLSNone err = %v, want ErrCleartextHost", err)
		}

		loopbackWithCreds := Config{
			Host:     "127.0.0.1",
			Port:     1025,
			Username: "user",
			Password: "secret",
			TLS:      TLSNone,
		}
		if _, err := NewStdlib(loopbackWithCreds); !errors.Is(err, ErrCleartextAuth) {
			t.Errorf("NewStdlib loopback cleartext auth err = %v, want ErrCleartextAuth", err)
		}
		if _, err := NewGoMail(loopbackWithCreds); !errors.Is(err, ErrCleartextAuth) {
			t.Errorf("NewGoMail loopback cleartext auth err = %v, want ErrCleartextAuth", err)
		}
	})

	// 2. Raw net/smtp.PlainAuth and go-mail's SMTPAuthPlain both refuse cleartext auth
	// when ServerInfo.Name is non-loopback, but ALLOW cleartext auth on "127.0.0.1"/"localhost"
	// and misclassify "127.0.0.2" as non-loopback.
	t.Run("raw_auth_loopback_quirk", func(t *testing.T) {
		auth := smtp.PlainAuth("", "user", "secret", "smtp.example.com")
		if _, _, err := auth.Start(&smtp.ServerInfo{Name: "smtp.example.com", TLS: false}); err == nil {
			t.Errorf("net/smtp.PlainAuth should refuse cleartext auth to smtp.example.com")
		}
		authLocal := smtp.PlainAuth("", "user", "secret", "127.0.0.1")
		if _, _, err := authLocal.Start(&smtp.ServerInfo{Name: "127.0.0.1", TLS: false}); err != nil {
			t.Errorf("net/smtp.PlainAuth unexpectedly refused 127.0.0.1: %v", err)
		}
		auth1272 := smtp.PlainAuth("", "user", "secret", "127.0.0.2")
		if _, _, err := auth1272.Start(&smtp.ServerInfo{Name: "127.0.0.2", TLS: false}); err == nil {
			t.Errorf("net/smtp.PlainAuth unexpectedly accepted 127.0.0.2 without TLS")
		}

		gmAuth := gomailsmtp.PlainAuth("", "user", "secret", "smtp.example.com", false)
		if _, _, err := gmAuth.Start(&gomailsmtp.ServerInfo{Name: "smtp.example.com", TLS: false}); err == nil {
			t.Errorf("go-mail/smtp.PlainAuth should refuse cleartext auth to smtp.example.com")
		}
		gmAuthLocal := gomailsmtp.PlainAuth("", "user", "secret", "127.0.0.1", false)
		if _, _, err := gmAuthLocal.Start(&gomailsmtp.ServerInfo{Name: "127.0.0.1", TLS: false}); err != nil {
			t.Errorf("go-mail/smtp.PlainAuth unexpectedly refused 127.0.0.1: %v", err)
		}
	})
}
