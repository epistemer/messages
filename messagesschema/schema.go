// Package messagesschema declares messages's settings for a cfgx app, so every
// app declares them the same way (interface §8.2):
//
//	var Messages = messagesschema.Group(
//		messagesschema.SMTP(),
//		messagesschema.Dir(),
//		messagesschema.WebPush(),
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

// Group returns the top-level "messages" cfgx group (GoName "Messages") containing core retry/retention/size keys,
// the "email" subgroup, and any optional transport subgroups (such as SMTP(), Dir(), WebPush()).
func Group(members ...dsl.Member) *dsl.GroupDef {
	keys := []dsl.Member{
		dsl.Int("retry.attempts", "Maximum delivery attempts per message").Default(5).Min(1).Max(20),
		dsl.Duration("retry.max_age", "Maximum age for retrying a queued message").Default(24 * time.Hour).Min(time.Minute),
		dsl.Duration("attempt_timeout", "Per-attempt delivery timeout and claim lease duration").Default(30 * time.Second).Min(time.Second).Max(5 * time.Minute),
		dsl.Duration("retention", "How long terminal delivery records are kept before pruning").Default(168 * time.Hour).Min(time.Minute),
		dsl.Int("max_size", "Maximum rendered message envelope size in bytes").Default(262144).Min(1024),
		dsl.Group("email", "Outgoing email",
			dsl.Enum("transport", "Email delivery transport", messages.EmailTransportSMTP, messages.EmailTransportDir).Required(),
			dsl.String("from.address", "Sender From email address").Required(),
			dsl.String("from.name", "Sender From display name").Default("").Mutable(),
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
func Dir() *dsl.GroupDef {
	return dsl.Group("dir", "Development file transport directory",
		dsl.Path("path", "Directory where delivered messages are written").Default(""),
	).GoName("Dir")
}

// WebPush returns the "webpush" subgroup (GoName "WebPush", nested under "messages") for messages/webpush.Config.
func WebPush() *dsl.GroupDef {
	return dsl.Group("webpush", "Web Push VAPID delivery",
		dsl.String("vapid_public_key", "VAPID P-256 public key, base64url-encoded").GoName("VAPIDPublicKey").Required(),
		dsl.Secret("vapid_private_key", "VAPID P-256 private key, base64url-encoded").GoName("VAPIDPrivateKey").Required(),
		dsl.String("subscriber", "VAPID contact URI (mailto: or https:)").Required(),
	).GoName("WebPush")
}
