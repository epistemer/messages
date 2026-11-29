package messages

import (
	"time"

	"go.etcd.io/bbolt"
)

// OutboxConfig is the getter interface read by OpenOutbox (A4, F40).
type OutboxConfig interface {
	MessagesOutbox() string // path of the outbox's own bbolt file
}

// OpenOutbox opens, or creates, the outbox's own bbolt file named by
// cfg.MessagesOutbox() with mode 0600, for New. Opening waits at most five
// seconds for the file lock, so a second process fails instead of hanging.
// The caller closes it after Run has returned.
func OpenOutbox(cfg OutboxConfig) (*bbolt.DB, error) {
	return bbolt.Open(cfg.MessagesOutbox(), 0o600, &bbolt.Options{Timeout: 5 * time.Second})
}
