package settings

import (
	"context"
	"testing"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/cfgx/cfgxtest"
	"github.com/epistemer/messages"
)

var _ messages.OutboxConfig = (*Serve)(nil)

func TestGenerated(t *testing.T) { cfgxtest.AssertGenerated(t) }

// With the app's defaults nothing is required: the app loads from an empty
// environment (A4, F38).
func TestDefaultsFromTheApp(t *testing.T) {
	s, err := LoadServe(context.Background(), cfgx.WithEnv(map[string]string{}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for name, c := range map[string]struct{ got, want any }{
		"email.transport":    {s.MessagesEmailTransport(), messages.EmailTransportDir},
		"email.from.address": {s.MessagesEmailFromAddress(), "app@app.example"},
		"email.from.name":    {s.MessagesEmailFromName(), "The App"},
		"outbox":             {s.MessagesOutbox(), "outbox.db"},
		"dir.path":           {s.MessagesDirPath(), "mail"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v; want %v", name, c.got, c.want)
		}
	}
}
