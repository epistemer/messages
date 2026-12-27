package messages

import (
	"context"
	"log/slog"

	"github.com/epistemer/errors"
)

// Deliver checks and renders msg as Send does, gives it to the channel's transport once, now, and returns what the
// transport said: nil means that it took the message. It is for a caller that must know how it went and repeats by
// itself, such as a job (epistemer/jobs), whose record then says "sent" or "not sent". Everything else calls Send.
//
// Nothing is stored, also for a kind that isn't Secret: there is no ID, no Record, no retry and no Event for the
// Recorder, and it needs neither Run nor Flush. The marks on the error say what to do with it:
//
//   - IsPermanent: trying again won't help. The transport marked it Permanent or Undeliverable, or the message was
//     refused before it was sent (ErrInvalidAddress, ErrTooLarge, ErrInvalidWindow for a NotAfter that has passed, ...).
//     errors.Is still finds which.
//   - RetryDelay: how long the transport asked to wait.
//   - any other error may go away. The message may even have arrived, when the answer was lost.
//
// The attempt has messages.attempt_timeout, and ends no later than ctx and NotAfter do. A NotBefore still ahead is
// ErrInvalidWindow, since Deliver doesn't wait. Each call is a message of its own with a new Envelope.ID, so a
// provider can't tell a repeat from a second message. Like Send it must not be called inside a transaction that
// others wait for: a transport may take the whole timeout.
//
// The error may hold what the provider wrote, the address included; the log lines don't.
func (m *Messages) Deliver(ctx context.Context, to Recipient, msg Message) error {
	if msg.scheduledNotBefore().After(m.now()) {
		return Permanent(ErrInvalidWindow)
	}
	env, _, err := m.prepare(ctx, to, msg)
	if err != nil {
		if k := errors.KindOf(err); k == errors.Invalid || k == errors.Conflict {
			return Permanent(err)
		}
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	env.Attempt = 1

	timeout := m.cfg.MessagesAttemptTimeout()
	if !env.NotAfter.IsZero() {
		left := env.NotAfter.Sub(m.now())
		if left <= 0 { // it passed while the message was rendered
			return Permanent(ErrInvalidWindow)
		}
		timeout = min(timeout, left)
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := m.transports[to.Channel].Deliver(dctx, env); err != nil {
		m.logMessage(slog.LevelWarn, "messages: delivery failed", env.ID, env.Kind, to.Channel, to.Address)
		return err
	}
	m.logMessage(slog.LevelInfo, "messages: delivered", env.ID, env.Kind, to.Channel, to.Address)
	return nil
}
