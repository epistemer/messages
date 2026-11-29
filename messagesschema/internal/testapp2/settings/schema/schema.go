// Package schema is a test app that gives messagesschema's keys its own
// defaults (A4, F38).
package schema

import (
	"github.com/epistemer/cfgx/dsl"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/messagesschema"
)

var storePath = dsl.Path("bolt", "Settings store file").Default("app.db")

// Storage holds the bbolt store path required by messages.email.from.name (Mutable).
var Storage = dsl.Group("storage", "Storage", storePath)

// Messages is the fragment with the app's own defaults.
var Messages = messagesschema.GroupWith(messagesschema.Defaults{
	Transport:   messages.EmailTransportDir,
	FromAddress: "app@app.example",
	FromName:    "The App",
	Outbox:      "outbox.db",
}, messagesschema.DirAt("mail"))

// App is the test application.
var App = dsl.App("app", "A test application with defaults", Storage, Messages).Store(storePath)

// Serve loads the messages configuration.
var Serve = dsl.Command("Serve").Uses(Messages)
