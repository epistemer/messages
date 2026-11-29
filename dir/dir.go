// Package dir implements a development messages.Transport that writes
// delivered Email (.eml), SMS (.txt), and Push (.json) envelopes atomically to
// a local directory with mode 0600 (§5.2.2, §8, D16, D19).
package dir // import "github.com/epistemer/messages/dir"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/epistemer/messages"
	"github.com/epistemer/messages/internal/rfc5322"
)

// Config is the getter interface read by the development directory transport (§8).
type Config interface {
	MessagesDirPath() string
}

type options struct {
	logger *slog.Logger
}

// Option configures a directory Transport.
type Option func(*options)

// WithLogger sets the logger used to emit the startup warning naming the directory path.
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.logger = l
		}
	}
}

// Transport writes each delivered envelope atomically to a 0600 file named <id>.eml (Email),
// <id>.txt (SMS), or <id>.json (Push) inside MessagesDirPath().
type Transport struct {
	path string
}

// New validates cfg (refusing an empty path), logs a warning that development files in path may hold secret codes, and returns a Transport.
func New(cfg Config, opts ...Option) (*Transport, error) {
	if cfg == nil {
		return nil, errors.New("dir: nil Config")
	}
	path := cfg.MessagesDirPath()
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("dir: empty directory path")
	}
	o := options{
		logger: slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.logger == nil {
		o.logger = slog.Default()
	}
	o.logger.Warn("messages/dir: development file transport writes messages and secret codes to disk", "path", path)
	return &Transport{path: path}, nil
}

type pushFile struct {
	ID       messages.ID       `json:"id"`
	Kind     string            `json:"kind"`
	To       string            `json:"to"`
	Subject  string            `json:"subject"`
	Text     string            `json:"text"`
	Data     map[string]string `json:"data"`
	NotAfter time.Time         `json:"not_after"`
}

// Deliver creates the directory with mode 0700 if needed and writes the envelope atomically via a 0600 temporary file and rename.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !isValidID(e.ID) {
		return messages.Permanent(fmt.Errorf("dir: invalid envelope id %q", e.ID))
	}

	var (
		ext  string
		data []byte
		err  error
	)
	switch e.To.Channel {
	case messages.Email:
		ext = ".eml"
		data, err = rfc5322.Build(e, time.Now())
		if err != nil {
			return messages.Permanent(err)
		}
	case messages.SMS:
		ext = ".txt"
		data = []byte(e.Text)
	case messages.Push:
		ext = ".json"
		data, err = json.Marshal(pushFile{
			ID:       e.ID,
			Kind:     e.Kind,
			To:       e.To.Address,
			Subject:  e.Subject,
			Text:     e.Text,
			Data:     e.Data,
			NotAfter: e.NotAfter,
		})
		if err != nil {
			return messages.Permanent(err)
		}
	default:
		return messages.Permanent(fmt.Errorf("dir: unsupported channel %s", e.To.Channel))
	}

	if err := os.MkdirAll(t.path, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(t.path, 0o700); err != nil {
		return err
	}

	target := filepath.Join(t.path, string(e.ID)+ext)
	tmp, err := os.CreateTemp(t.path, ".tmp-"+string(e.ID)+"-*")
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
	if err := tmp.Sync(); err != nil {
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

func isValidID(id messages.ID) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
