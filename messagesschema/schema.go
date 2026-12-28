// Package messagesschema declares messages's settings for a cfgx app, so every
// app declares them the same way (interface §8.2):
//
//	var Messages = messagesschema.Group(
//		messagesschema.SMTP(),
//		messagesschema.Dir(),
//		messagesschema.WebPush(),
//		messagesschema.FCM(),
//	)
//	var Serve = dsl.Command("Serve").Uses(Messages /* , … */)
//
// Every group and initialism-bearing key is pinned with GoName so generated
// getter names never depend on the app's App.Initialisms.
package messagesschema // import "github.com/epistemer/messages/messagesschema"

import (
	"time"

	"github.com/epistemer/cfgx/dsl"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/smtp"
)

// Defaults gives an app its own defaults for keys the fragment would
// otherwise leave required or empty (A4, F38). A zero field keeps the
// fragment's own default; a non-zero FromAddress makes from.address optional,
// and a non-zero Transport makes email.transport optional.
type Defaults struct {
	Transport   messages.EmailTransport // email.transport
	FromAddress string                  // email.from.address
	FromName    string                  // email.from.name
	Outbox      string                  // outbox, the outbox's own bbolt file
}

// Group returns the top-level "messages" cfgx group (GoName "Messages") containing core retry/retention/size keys,
// the "email" subgroup, the outbox path, and any optional transport subgroups (such as SMTP(), Dir(), WebPush(), FCM()).
func Group(members ...dsl.Member) *dsl.GroupDef { return GroupWith(Defaults{}, members...) }

// GroupWith is Group with the app's own defaults (A4, F38).
func GroupWith(d Defaults, members ...dsl.Member) *dsl.GroupDef {
	transport := dsl.Enum("transport", "Email delivery transport", messages.EmailTransportSMTP, messages.EmailTransportDir)
	if d.Transport != "" {
		transport = transport.Default(d.Transport)
	} else {
		transport = transport.Required()
	}
	from := dsl.String("from.address", "Sender From email address")
	if d.FromAddress != "" {
		from = from.Default(d.FromAddress)
	} else {
		from = from.Required()
	}
	outbox := d.Outbox
	if outbox == "" {
		outbox = "messages.db"
	}
	keys := []dsl.Member{
		dsl.Path("outbox", "The outbox's own bbolt file").Default(outbox),
		dsl.Int("retry.attempts", "Maximum delivery attempts per message").Default(5).Min(1).Max(20),
		dsl.Duration("retry.max_age", "Maximum age for retrying a queued message").Default(24 * time.Hour).Min(time.Minute),
		dsl.Duration("attempt_timeout", "Per-attempt delivery timeout and claim lease duration").Default(30 * time.Second).Min(time.Second).Max(5 * time.Minute),
		dsl.Duration("retention", "How long terminal delivery records are kept before pruning").Default(168 * time.Hour).Min(time.Minute),
		dsl.Int("max_size", "Maximum rendered message envelope size in bytes").Default(262144).Min(1024),
		dsl.Group("email", "Outgoing email",
			transport,
			from,
			dsl.String("from.name", "Sender From display name").Default(d.FromName).Mutable(),
			dsl.String("domain", "Domain for Message-ID headers; uses from.address domain when empty").Default(""),
		).GoName("Email"),
	}
	return dsl.Group("messages", "Message delivery and outbox", append(keys, members...)...).GoName("Messages")
}

// SMTP returns the "smtp" subgroup (GoName "SMTP", nested under "messages") for messages/smtp.Config.
func SMTP() *dsl.GroupDef {
	return dsl.Group("smtp", "SMTP email transport",
		dsl.String("host", "SMTP server host").Default("localhost"),
		dsl.Int("port", "SMTP server port").Default(587).Range(1, 65535),
		dsl.String("username", "SMTP authentication username").Default(""),
		dsl.Secret("password", "SMTP authentication password"),
		dsl.Enum("tls", "SMTP transport encryption mode", smtp.TLSStartTLS, smtp.TLSImplicit, smtp.TLSNone).GoName("TLS").Default(smtp.TLSStartTLS),
		dsl.Duration("timeout", "Per-connection SMTP timeout").Default(10*time.Second).Min(time.Second),
	).GoName("SMTP")
}

// Dir returns the "dir" subgroup (GoName "Dir", nested under "messages") for messages/dir.Config.
func Dir() *dsl.GroupDef { return DirAt("") }

// DirAt is Dir with the app's own default directory (A4, F38).
func DirAt(path string) *dsl.GroupDef {
	return dsl.Group("dir", "Development file transport directory",
		dsl.Path("path", "Directory where delivered messages are written").Default(path),
	).GoName("Dir")
}

// WebPush returns the "webpush" subgroup (GoName "WebPush", nested under "messages") for messages/webpush.Config.
//
// Its keys aren't Required (A6, Confab F77): every command that uses the
// messages group would otherwise need the VAPID pair, though only the one
// that sends push does. webpush.New refuses an empty key, so a deployment
// that sends push fails when it starts, naming the keys to set.
func WebPush() *dsl.GroupDef {
	return dsl.Group("webpush", "Web Push VAPID delivery",
		dsl.String("vapid_public_key", "VAPID P-256 public key, base64url-encoded; required by the command that sends push").GoName("VAPIDPublicKey").Default(""),
		dsl.Secret("vapid_private_key", "VAPID P-256 private key, base64url-encoded; required by the command that sends push").GoName("VAPIDPrivateKey"),
		dsl.String("subscriber", "VAPID contact URI (mailto: or https:); required by the command that sends push").Default(""),
	).GoName("WebPush")
}

// FCM returns the "fcm" subgroup (GoName "FCM", nested under "messages") for messages/fcm.Config.
//
// Its key isn't Required, as WebPush's aren't: fcm.New refuses an empty one, and an app that
// reads the key from its own store (fcm.WithKey) leaves the group out.
func FCM() *dsl.GroupDef {
	return dsl.Group("fcm", "Push to phones through Firebase Cloud Messaging",
		dsl.Secret("key", "The key file (JSON) of a Firebase service account, whole; required by the command that sends push"),
	).GoName("FCM")
}
