package wire_test

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/dir"
	"github.com/epistemer/messages/smtp"
	"github.com/epistemer/messages/wire"
)

type stubEmailConfig struct {
	transport messages.EmailTransport
	host      string
	port      int
	user      string
	pass      cfgx.Secret
	tlsMode   smtp.TLSMode
	timeout   time.Duration
	dirPath   string
}

func (c stubEmailConfig) MessagesEmailTransport() messages.EmailTransport { return c.transport }
func (c stubEmailConfig) MessagesSMTPHost() string                        { return c.host }
func (c stubEmailConfig) MessagesSMTPPort() int                           { return c.port }
func (c stubEmailConfig) MessagesSMTPUsername() string                    { return c.user }
func (c stubEmailConfig) MessagesSMTPPassword() cfgx.Secret               { return c.pass }
func (c stubEmailConfig) MessagesSMTPTLS() smtp.TLSMode                   { return c.tlsMode }
func (c stubEmailConfig) MessagesSMTPTimeout() time.Duration              { return c.timeout }
func (c stubEmailConfig) MessagesDirPath() string                         { return c.dirPath }

func TestNewEmailTransport(t *testing.T) {
	t.Run("smtp", func(t *testing.T) {
		cfg := stubEmailConfig{
			transport: messages.EmailTransportSMTP,
			host:      "localhost",
			port:      587,
			tlsMode:   smtp.TLSStartTLS,
			timeout:   10 * time.Second,
		}
		tr, err := wire.NewEmailTransport(cfg, nil)
		if err != nil {
			t.Fatalf("NewEmailTransport(smtp): %v", err)
		}
		if _, ok := tr.(*smtp.Transport); !ok {
			t.Fatalf("transport type = %T, want *smtp.Transport", tr)
		}
	})

	t.Run("dir", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		outDir := filepath.Join(t.TempDir(), "mail")
		cfg := stubEmailConfig{
			transport: messages.EmailTransportDir,
			dirPath:   outDir,
		}
		tr, err := wire.NewEmailTransport(cfg, logger)
		if err != nil {
			t.Fatalf("NewEmailTransport(dir): %v", err)
		}
		if _, ok := tr.(*dir.Transport); !ok {
			t.Fatalf("transport type = %T, want *dir.Transport", tr)
		}
		if !strings.Contains(logBuf.String(), outDir) {
			t.Errorf("dir startup warning %q does not contain %q", logBuf.String(), outDir)
		}
	})

	t.Run("empty", func(t *testing.T) {
		cfg := stubEmailConfig{transport: ""}
		if _, err := wire.NewEmailTransport(cfg, nil); err == nil {
			t.Fatal("NewEmailTransport(empty) succeeded, want error")
		}
	})

	t.Run("unknown", func(t *testing.T) {
		cfg := stubEmailConfig{transport: messages.EmailTransport("sendmail")}
		if _, err := wire.NewEmailTransport(cfg, nil); err == nil {
			t.Fatal("NewEmailTransport(unknown) succeeded, want error")
		}
	})

	t.Run("nil_config", func(t *testing.T) {
		if _, err := wire.NewEmailTransport(nil, nil); err == nil {
			t.Fatal("NewEmailTransport(nil) succeeded, want error")
		}
	})
}
