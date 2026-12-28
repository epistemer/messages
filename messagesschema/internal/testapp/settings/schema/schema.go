// Package schema is a test app configuration, to check that what cfgx
// generates from messagesschema's groups satisfies the Config interfaces of
// messages, messages/smtp, messages/dir, messages/webpush, and messages/fcm.
package schema

import (
	"github.com/epistemer/cfgx/dsl"

	"github.com/epistemer/messages/messagesschema"
)

var storePath = dsl.Path("bolt", "Settings store file").Default("app.db")

// Storage holds the bbolt store path required by messages.email.from.name (Mutable).
var Storage = dsl.Group("storage", "Storage", storePath)

// Messages is messages's schema fragment with all transport subgroups nested.
var Messages = messagesschema.Group(
	messagesschema.SMTP(),
	messagesschema.Dir(),
	messagesschema.WebPush(),
	messagesschema.FCM(),
)

// App is the test application.
var App = dsl.App("app", "A test application", Storage, Messages).Store(storePath)

// Serve loads the full messages configuration.
var Serve = dsl.Command("Serve").Uses(Messages)
