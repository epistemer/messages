// Package authmessages implements auth.Sender with default i18n texts and HTML
// email layout for auth's eight message kinds.
package authmessages // import "github.com/epistemer/messages/authmessages"

import (
	"context"
	stderrors "errors"
	"fmt"

	"github.com/epistemer/auth"
	"github.com/epistemer/errors"
	"github.com/epistemer/i18n"
	"github.com/epistemer/messages"
)

// Links builds the application URLs for auth messages that carry a token.
// Either function may be nil if the app does not use that flow yet; sending that kind then returns ErrMissingLinkBuilder (ADR 0004 F1).
type Links struct {
	Recovery   func(ctx context.Context, token string) (string, error)
	Invitation func(ctx context.Context, token string) (string, error)
}

// Locale looks up a user's preferred BCP 47 locale tag; returning "" falls back to i18n.Code(ctx).Code, then the translator's default locale (ADR 0004 F2).
type Locale func(ctx context.Context, u auth.UserID) (string, error)

type options struct {
	locale  Locale
	title   i18n.Ter
	deliver bool
}

// Option configures an auth.Sender at New.
type Option func(*options)

// WithLocale configures the user locale lookup function (not called when auth.Message.User == "").
func WithLocale(l Locale) Option {
	return func(o *options) {
		o.locale = l
	}
}

// WithTitle sets the app's brand title (such as a white-label branding.title key) rendered in the HTML email header; when omitted, the header brand line is omitted (ADR 0004 F4).
func WithTitle(t i18n.Ter) Option {
	return func(o *options) {
		o.title = t
	}
}

// WithDeliver makes the Sender give each message to its transport at once with messages.Deliver, and Send return what
// the transport said, marks included. Nothing is queued or tried again, so it is for a Sender used inside a job, which
// repeats by itself and has a record to change when the message can't be sent. It is off by default.
//
// Never use it for sign-in or recovery pages, or any other auth that answers the public: how long Send takes, and its
// error, would tell a stranger which addresses have an account.
func WithDeliver() Option {
	return func(o *options) {
		o.deliver = true
	}
}

// ErrMissingLinkBuilder is returned by Sender.Send when auth requests MsgRecoveryLink or MsgInvitation and the corresponding Links function is nil.
var ErrMissingLinkBuilder = errors.Key("errors.messages.auth_missing_link_builder", "link builder is not configured for this authentication message", errors.Internal)

var (
	l10nSignInCodeSubject = i18n.Key("messages.auth.sign_in_code.subject", "Your sign-in code")
	l10nSignInCodeText    = i18n.Key("messages.auth.sign_in_code.text", "Your sign-in code is %s.")

	l10nRecoveryCodeSubject = i18n.Key("messages.auth.recovery_code.subject", "Your account recovery code")
	l10nRecoveryCodeText    = i18n.Key("messages.auth.recovery_code.text", "Your recovery code is %s.")

	l10nRecoveryLinkSubject = i18n.Key("messages.auth.recovery_link.subject", "Reset your password")
	l10nRecoveryLinkText    = i18n.Key("messages.auth.recovery_link.text", "Open this link to reset your password: %s")

	l10nInvitationSubject = i18n.Key("messages.auth.invitation.subject", "You have been invited")
	l10nInvitationText    = i18n.Key("messages.auth.invitation.text", "Open this link to accept your invitation and set a password: %s")

	l10nPasswordChangedSubject = i18n.Key("messages.auth.password_changed.subject", "Your password was changed")
	l10nPasswordChangedText    = i18n.Key("messages.auth.password_changed.text", "The password on your account was changed. If this was not you, recover your account at once.")

	l10nNewDeviceSubject = i18n.Key("messages.auth.new_device.subject", "New sign-in from a device")
	l10nNewDeviceText    = i18n.Key("messages.auth.new_device.text", "A new device was remembered on your account.")

	l10nFactorAddedSubject = i18n.Key("messages.auth.factor_added.subject", "A second factor was added")
	l10nFactorAddedText    = i18n.Key("messages.auth.factor_added.text", "A new second factor was added to your account.")

	l10nFactorRemovedSubject = i18n.Key("messages.auth.factor_removed.subject", "A second factor was removed")
	l10nFactorRemovedText    = i18n.Key("messages.auth.factor_removed.text", "A second factor was removed from your account.")
)

type codeData struct {
	code  string
	title i18n.Ter
}

type linkData struct {
	url   string
	title i18n.Ter
}

type noticeData struct {
	title i18n.Ter
}

var (
	signInCodeKind = messages.Declare(messages.Spec[codeData]{
		Key:      "auth.sign_in_code",
		Channels: messages.Email | messages.SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ codeData) string { return l10nSignInCodeSubject.T(ctx) },
		Text:     func(ctx context.Context, d codeData) string { return l10nSignInCodeText.T(ctx, d.code) },
		HTML: func(ctx context.Context, d codeData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nSignInCodeSubject.T(ctx), l10nSignInCodeText.T(ctx, d.code), d.code)
		},
	})

	recoveryCodeKind = messages.Declare(messages.Spec[codeData]{
		Key:      "auth.recovery_code",
		Channels: messages.Email | messages.SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ codeData) string { return l10nRecoveryCodeSubject.T(ctx) },
		Text:     func(ctx context.Context, d codeData) string { return l10nRecoveryCodeText.T(ctx, d.code) },
		HTML: func(ctx context.Context, d codeData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nRecoveryCodeSubject.T(ctx), l10nRecoveryCodeText.T(ctx, d.code), d.code)
		},
	})

	recoveryLinkKind = messages.Declare(messages.Spec[linkData]{
		Key:      "auth.recovery_link",
		Channels: messages.Email | messages.SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ linkData) string { return l10nRecoveryLinkSubject.T(ctx) },
		Text:     func(ctx context.Context, d linkData) string { return l10nRecoveryLinkText.T(ctx, d.url) },
		HTML: func(ctx context.Context, d linkData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nRecoveryLinkSubject.T(ctx), l10nRecoveryLinkText.T(ctx, d.url), d.url)
		},
	})

	invitationKind = messages.Declare(messages.Spec[linkData]{
		Key:      "auth.invitation",
		Channels: messages.Email | messages.SMS,
		Secret:   true,
		Subject:  func(ctx context.Context, _ linkData) string { return l10nInvitationSubject.T(ctx) },
		Text:     func(ctx context.Context, d linkData) string { return l10nInvitationText.T(ctx, d.url) },
		HTML: func(ctx context.Context, d linkData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nInvitationSubject.T(ctx), l10nInvitationText.T(ctx, d.url), d.url)
		},
	})

	passwordChangedKind = messages.Declare(messages.Spec[noticeData]{
		Key:      "auth.password_changed",
		Channels: messages.Email | messages.SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ noticeData) string { return l10nPasswordChangedSubject.T(ctx) },
		Text:     func(ctx context.Context, _ noticeData) string { return l10nPasswordChangedText.T(ctx) },
		HTML: func(ctx context.Context, d noticeData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nPasswordChangedSubject.T(ctx), l10nPasswordChangedText.T(ctx), "")
		},
	})

	newDeviceKind = messages.Declare(messages.Spec[noticeData]{
		Key:      "auth.new_device",
		Channels: messages.Email | messages.SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ noticeData) string { return l10nNewDeviceSubject.T(ctx) },
		Text:     func(ctx context.Context, _ noticeData) string { return l10nNewDeviceText.T(ctx) },
		HTML: func(ctx context.Context, d noticeData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nNewDeviceSubject.T(ctx), l10nNewDeviceText.T(ctx), "")
		},
	})

	factorAddedKind = messages.Declare(messages.Spec[noticeData]{
		Key:      "auth.factor_added",
		Channels: messages.Email | messages.SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ noticeData) string { return l10nFactorAddedSubject.T(ctx) },
		Text:     func(ctx context.Context, _ noticeData) string { return l10nFactorAddedText.T(ctx) },
		HTML: func(ctx context.Context, d noticeData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nFactorAddedSubject.T(ctx), l10nFactorAddedText.T(ctx), "")
		},
	})

	factorRemovedKind = messages.Declare(messages.Spec[noticeData]{
		Key:      "auth.factor_removed",
		Channels: messages.Email | messages.SMS,
		Secret:   false,
		Subject:  func(ctx context.Context, _ noticeData) string { return l10nFactorRemovedSubject.T(ctx) },
		Text:     func(ctx context.Context, _ noticeData) string { return l10nFactorRemovedText.T(ctx) },
		HTML: func(ctx context.Context, d noticeData) messages.Renderer {
			return messages.EmailLayout(d.title, l10nFactorRemovedSubject.T(ctx), l10nFactorRemovedText.T(ctx), "")
		},
	})
)

type sender struct {
	send   func(context.Context, messages.Recipient, messages.Message) error
	links  Links
	locale Locale
	title  i18n.Ter
}

// New returns an auth.Sender that renders and queues auth's eight message kinds through m (or, WithDeliver, delivers them).
// It fails with an error if m is nil.
func New(m *messages.Messages, links Links, opts ...Option) (auth.Sender, error) {
	if m == nil {
		return nil, errors.New("authmessages: nil Messages")
	}
	var o options
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	send := func(ctx context.Context, to messages.Recipient, msg messages.Message) error {
		_, err := m.Send(ctx, to, msg)
		return err
	}
	if o.deliver {
		send = m.Deliver
	}
	return &sender{
		send:   send,
		links:  links,
		locale: o.locale,
		title:  o.title,
	}, nil
}

func mapChannel(ch auth.Channel) (messages.Channel, error) {
	switch ch {
	case auth.ChannelEmail:
		return messages.Email, nil
	case auth.ChannelSMS:
		return messages.SMS, nil
	default:
		return 0, messages.Permanent(fmt.Errorf("authmessages: unknown auth.Channel %d", ch))
	}
}

func (s *sender) Send(ctx context.Context, am auth.Message) error {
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
	if loc == "" {
		if ctxLoc := i18n.Code(ctx); ctxLoc.Code != "" {
			loc = ctxLoc.Code
		}
	}

	var msg messages.Message
	switch am.Kind {
	case auth.MsgSignInCode:
		msg = signInCodeKind.With(codeData{code: am.Code, title: s.title}).NotAfter(am.Expires)
	case auth.MsgRecoveryCode:
		msg = recoveryCodeKind.With(codeData{code: am.Code, title: s.title}).NotAfter(am.Expires)
	case auth.MsgRecoveryLink:
		if s.links.Recovery == nil {
			return ErrMissingLinkBuilder
		}
		u, err := s.links.Recovery(ctx, am.Token)
		if err != nil {
			return err
		}
		msg = recoveryLinkKind.With(linkData{url: u, title: s.title}).NotAfter(am.Expires)
	case auth.MsgInvitation:
		if s.links.Invitation == nil {
			return ErrMissingLinkBuilder
		}
		u, err := s.links.Invitation(ctx, am.Token)
		if err != nil {
			return err
		}
		msg = invitationKind.With(linkData{url: u, title: s.title}).NotAfter(am.Expires)
	case auth.MsgPasswordChanged:
		msg = passwordChangedKind.With(noticeData{title: s.title})
	case auth.MsgNewDevice:
		msg = newDeviceKind.With(noticeData{title: s.title})
	case auth.MsgFactorAdded:
		msg = factorAddedKind.With(noticeData{title: s.title})
	case auth.MsgFactorRemoved:
		msg = factorRemovedKind.With(noticeData{title: s.title})
	default:
		return messages.Permanent(fmt.Errorf("authmessages: unknown auth.MessageKind %d", am.Kind))
	}

	to := messages.Recipient{
		Channel: ch,
		Address: am.To,
		Locale:  loc,
	}
	// A6 (Confab F58): tag the message with the user it is about, so an
	// activity page can tell whom a delivery was for without the address. A
	// user id that fails the tag's rules (too long, not printable) sends
	// untagged: the code or link must still reach its owner.
	if am.User != "" {
		err = s.send(ctx, to, msg.WithSubject(string(am.User)))
		if !stderrors.Is(err, messages.ErrInvalidSubject) {
			return err
		}
	}
	return s.send(ctx, to, msg)
}
