package settings

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/cfgx/cfgxtest"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/fcm"
	"github.com/epistemer/messages/smtp"
	"github.com/epistemer/messages/webpush"
)

// Compile-time assertions that *Serve satisfies the Config interfaces of
// messages, messages/smtp, messages/dir, messages/webpush, and messages/fcm (interface §8.2).
var (
	_ messages.Config       = (*Serve)(nil)
	_ messages.OutboxConfig = (*Serve)(nil)
	_ smtp.Config           = (*Serve)(nil)
	_ webpush.Config        = (*Serve)(nil)
	_ fcm.Config            = (*Serve)(nil)
)

// messages/dir is implemented on its own milestone branch; assert its locked
// interface §5.2.2 / §8.2 directly until merged.
var _ interface {
	MessagesDirPath() string
} = (*Serve)(nil)

// Messages (the generated group interface for messagesschema.Group(SMTP(), Dir(), WebPush(), FCM()))
// has exactly the 21 getters in interface.md §8.2.
var _ interface {
	MessagesRetryAttempts() int
	MessagesRetryMaxAge() time.Duration
	MessagesAttemptTimeout() time.Duration
	MessagesRetention() time.Duration
	MessagesMaxSize() int
	MessagesOutbox() string
	MessagesEmailTransport() messages.EmailTransport
	MessagesEmailFromAddress() string
	MessagesEmailFromName() string
	MessagesEmailDomain() string
	MessagesSMTPHost() string
	MessagesSMTPPort() int
	MessagesSMTPUsername() string
	MessagesSMTPPassword() cfgx.Secret
	MessagesSMTPTLS() smtp.TLSMode
	MessagesSMTPTimeout() time.Duration
	MessagesDirPath() string
	MessagesWebPushVAPIDPublicKey() string
	MessagesWebPushVAPIDPrivateKey() cfgx.Secret
	MessagesWebPushSubscriber() string
	MessagesFCMKey() cfgx.Secret
} = (Messages)(nil)

func TestGenerated(t *testing.T) { cfgxtest.AssertGenerated(t) }

func TestExactGetters(t *testing.T) {
	want := []string{
		"MessagesAttemptTimeout",
		"MessagesDirPath",
		"MessagesEmailDomain",
		"MessagesEmailFromAddress",
		"MessagesEmailFromName",
		"MessagesEmailTransport",
		"MessagesFCMKey",
		"MessagesMaxSize",
		"MessagesOutbox",
		"MessagesRetention",
		"MessagesRetryAttempts",
		"MessagesRetryMaxAge",
		"MessagesSMTPHost",
		"MessagesSMTPPassword",
		"MessagesSMTPPort",
		"MessagesSMTPTLS",
		"MessagesSMTPTimeout",
		"MessagesSMTPUsername",
		"MessagesWebPushSubscriber",
		"MessagesWebPushVAPIDPrivateKey",
		"MessagesWebPushVAPIDPublicKey",
	}
	typ := reflect.TypeFor[Messages]()
	var got []string
	for i := 0; i < typ.NumMethod(); i++ {
		got = append(got, typ.Method(i).Name)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("Messages interface methods = %v; want %v", got, want)
	}
}

func baseEnv(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"APP_STORAGE_BOLT":                       filepath.Join(t.TempDir(), "app.db"),
		"APP_MESSAGES_EMAIL_TRANSPORT":           "smtp",
		"APP_MESSAGES_EMAIL_FROM_ADDRESS":        "noreply@example.com",
		"APP_MESSAGES_WEBPUSH_VAPID_PUBLIC_KEY":  "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U",
		"APP_MESSAGES_WEBPUSH_VAPID_PRIVATE_KEY": "UUxI4O8-FbRouAevSmBQ6o18hgE4nSG3qwvJTfKc-ls",
		"APP_MESSAGES_WEBPUSH_SUBSCRIBER":        "mailto:ops@example.com",
	}
}

func TestDefaultsAndMutable(t *testing.T) {
	s, err := LoadServe(context.Background(), cfgx.WithEnv(baseEnv(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for name, c := range map[string]struct{ got, want any }{
		"retry.attempts":           {s.MessagesRetryAttempts(), 5},
		"retry.max_age":            {s.MessagesRetryMaxAge(), 24 * time.Hour},
		"attempt_timeout":          {s.MessagesAttemptTimeout(), 30 * time.Second},
		"retention":                {s.MessagesRetention(), 168 * time.Hour},
		"max_size":                 {s.MessagesMaxSize(), 262144},
		"outbox":                   {s.MessagesOutbox(), "messages.db"},
		"email.transport":          {s.MessagesEmailTransport(), messages.EmailTransportSMTP},
		"email.from.address":       {s.MessagesEmailFromAddress(), "noreply@example.com"},
		"email.from.name":          {s.MessagesEmailFromName(), ""},
		"email.domain":             {s.MessagesEmailDomain(), ""},
		"smtp.host":                {s.MessagesSMTPHost(), "localhost"},
		"smtp.port":                {s.MessagesSMTPPort(), 587},
		"smtp.username":            {s.MessagesSMTPUsername(), ""},
		"smtp.tls":                 {s.MessagesSMTPTLS(), smtp.TLSStartTLS},
		"smtp.timeout":             {s.MessagesSMTPTimeout(), 10 * time.Second},
		"dir.path":                 {s.MessagesDirPath(), ""},
		"webpush.subscriber":       {s.MessagesWebPushSubscriber(), "mailto:ops@example.com"},
		"webpush.vapid_public_key": {s.MessagesWebPushVAPIDPublicKey(), "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %v; want %v", name, c.got, c.want)
		}
	}
	if s.MessagesSMTPPassword().IsSet() {
		t.Error("MessagesSMTPPassword should be unset by default")
	}
	if !s.MessagesWebPushVAPIDPrivateKey().Equal("UUxI4O8-FbRouAevSmBQ6o18hgE4nSG3qwvJTfKc-ls") {
		t.Error("MessagesWebPushVAPIDPrivateKey did not match expected secret")
	}

	// messages.email.from.name is Mutable().
	if err := s.Update(context.Background(), func(u *Update) error {
		u.SetMessagesEmailFromName("Acme Notifications")
		return nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	if got := s.MessagesEmailFromName(); got != "Acme Notifications" {
		t.Errorf("MessagesEmailFromName after Update = %q; want %q", got, "Acme Notifications")
	}
}

func TestConstraintsAndRequired(t *testing.T) {
	load := func(env, v string) error {
		e := baseEnv(t)
		if env != "" {
			e[env] = v
		}
		s, err := LoadServe(context.Background(), cfgx.WithEnv(e))
		if s != nil {
			_ = s.Close()
		}
		return err
	}

	for key, c := range map[string]struct{ lo, hi, below, above string }{
		"RETRY_ATTEMPTS":  {"1", "20", "-1", "21"},
		"RETRY_MAX_AGE":   {"1m", "", "59s", ""},
		"ATTEMPT_TIMEOUT": {"1s", "5m", "999ms", "5m1s"},
		"RETENTION":       {"1m", "", "59s", ""},
		"MAX_SIZE":        {"1024", "", "1023", ""},
		"SMTP_PORT":       {"1", "65535", "-1", "65536"},
		"SMTP_TIMEOUT":    {"1s", "", "999ms", ""},
		"EMAIL_TRANSPORT": {"smtp", "dir", "invalid", ""},
		"SMTP_TLS":        {"starttls", "none", "invalid", ""},
	} {
		env := "APP_MESSAGES_" + key
		for _, v := range []string{c.lo, c.hi} {
			if v != "" {
				if err := load(env, v); err != nil {
					t.Errorf("%s=%s: %v", env, v, err)
				}
			}
		}
		for _, v := range []string{c.below, c.above} {
			if v != "" && load(env, v) == nil {
				t.Errorf("%s=%s was accepted", env, v)
			}
		}
	}

	for _, missing := range []string{
		"APP_MESSAGES_EMAIL_TRANSPORT",
		"APP_MESSAGES_EMAIL_FROM_ADDRESS",
	} {
		e := baseEnv(t)
		delete(e, missing)
		s, err := LoadServe(context.Background(), cfgx.WithEnv(e))
		if s != nil {
			_ = s.Close()
		}
		if err == nil {
			t.Errorf("a config without %s was accepted", missing)
		}
	}
}

// A6 (Confab F77): the Web Push keys aren't required, so a command that
// doesn't send push loads without them; webpush.New is what refuses them.
func TestWebPushKeysAreOptional(t *testing.T) {
	e := baseEnv(t)
	for _, k := range []string{
		"APP_MESSAGES_WEBPUSH_VAPID_PUBLIC_KEY",
		"APP_MESSAGES_WEBPUSH_VAPID_PRIVATE_KEY",
		"APP_MESSAGES_WEBPUSH_SUBSCRIBER",
	} {
		delete(e, k)
	}
	s, err := LoadServe(context.Background(), cfgx.WithEnv(e))
	if err != nil {
		t.Fatalf("a config without the Web Push keys was refused: %v", err)
	}
	defer s.Close()
	if s.MessagesWebPushVAPIDPublicKey() != "" || s.MessagesWebPushVAPIDPrivateKey().Reveal() != "" || s.MessagesWebPushSubscriber() != "" {
		t.Errorf("unset Web Push keys aren't empty: %q %q", s.MessagesWebPushVAPIDPublicKey(), s.MessagesWebPushSubscriber())
	}
}
