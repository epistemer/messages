// Package wire constructs the configured email messages.Transport (messages/smtp
// or messages/dir) from an application configuration satisfying EmailConfig (§8.1, D11).
package wire // import "github.com/epistemer/messages/wire"

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/epistemer/messages"
	"github.com/epistemer/messages/dir"
	"github.com/epistemer/messages/smtp"
)

// EmailConfig combines the email transport selector with smtp.Config and dir.Config.
type EmailConfig interface {
	MessagesEmailTransport() messages.EmailTransport
	smtp.Config
	dir.Config
}

// NewEmailTransport constructs either an *smtp.Transport or a *dir.Transport according to cfg.MessagesEmailTransport(),
// failing with an error if the setting is empty or unknown.
func NewEmailTransport(cfg EmailConfig, logger *slog.Logger) (messages.Transport, error) {
	if cfg == nil {
		return nil, errors.New("wire: nil EmailConfig")
	}
	switch mode := cfg.MessagesEmailTransport(); mode {
	case messages.EmailTransportSMTP:
		return smtp.New(cfg)
	case messages.EmailTransportDir:
		return dir.New(cfg, dir.WithLogger(logger))
	case "":
		return nil, errors.New("wire: messages.email.transport is empty")
	default:
		return nil, fmt.Errorf("wire: unknown email transport %q", mode)
	}
}
