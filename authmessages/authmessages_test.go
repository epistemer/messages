package authmessages_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epistemer/auth"
	"github.com/epistemer/errors"
	"github.com/epistemer/i18n"
	"github.com/epistemer/i18n/i18ntest"
	"github.com/epistemer/messages"
	"github.com/epistemer/messages/authmessages"
	"github.com/epistemer/messages/authmessages/internal/testtext"
	"go.etcd.io/bbolt"
)

var testAppTitle = i18n.Key("branding.title", "Confab")

type testConfig struct{}

func (testConfig) MessagesRetryAttempts() int            { return 3 }
func (testConfig) MessagesRetryMaxAge() time.Duration    { return 24 * time.Hour }
func (testConfig) MessagesAttemptTimeout() time.Duration { return 10 * time.Second }
func (testConfig) MessagesRetention() time.Duration      { return 7 * 24 * time.Hour }
func (testConfig) MessagesMaxSize() int                  { return 262144 }
func (testConfig) MessagesEmailFromAddress() string      { return "noreply@confab.example" }
func (testConfig) MessagesEmailFromName() string         { return "Confab" }
func (testConfig) MessagesEmailDomain() string           { return "confab.example" }

type recordingTransport struct {
	mu   sync.Mutex
	sent []messages.Envelope
}

func (r *recordingTransport) Deliver(_ context.Context, e messages.Envelope) error {
	r.mu.Lock()
	r.sent = append(r.sent, e)
	r.mu.Unlock()
	return nil
}

func (r *recordingTransport) Sent() []messages.Envelope {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]messages.Envelope, len(r.sent))
	copy(out, r.sent)
	return out
}

func setupTranslator(t *testing.T) *i18n.Translator {
	t.Helper()
	tr := i18ntest.New(t, i18n.Locale{Code: "en", NativeName: "English", FlagCode: "gb"})
	ar := i18n.Locale{Code: "ar", FlagCode: "eg", RTL: true}
	if err := tr.CreateLocale(ar); err != nil {
		t.Fatalf("CreateLocale(ar): %v", err)
	}
	entries, err := tr.Search(ar.Code, i18n.Query{})
	if err != nil {
		t.Fatalf("tr.Search: %v", err)
	}
	for _, e := range entries {
		if err := tr.Set(ar.Code, e.Key, testtext.Arabic(e.Source)); err != nil {
			t.Fatalf("tr.Set(ar, %s): %v", e.Key, err)
		}
	}
	return tr
}

func setupMessages(t *testing.T, tr *i18n.Translator, now time.Time) (*messages.Messages, *bbolt.DB, string, *recordingTransport, *recordingTransport) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "outbox.db")
	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})

	emailTr := &recordingTransport{}
	smsTr := &recordingTransport{}
	m, err := messages.New(
		db,
		testConfig{},
		tr,
		messages.WithClock(func() time.Time { return now }),
		messages.WithTransport(messages.Email, emailTr),
		messages.WithTransport(messages.SMS, smsTr),
	)
	if err != nil {
		t.Fatalf("messages.New: %v", err)
	}
	return m, db, dbPath, emailTr, smsTr
}

func TestAllEightKindsEnAndAr(t *testing.T) {
	tr := setupTranslator(t)
	now := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	m, db, dbPath, emailTr, smsTr := setupMessages(t, tr, now)

	userLocales := map[auth.UserID]string{
		"u-en": "en",
		"u-ar": "ar",
	}

	sender, err := authmessages.New(
		m,
		authmessages.Links{
			Recovery: func(_ context.Context, token string) (string, error) {
				return "https://confab.example/admin/recover?token=" + token, nil
			},
			Invitation: func(_ context.Context, token string) (string, error) {
				return "https://confab.example/admin/invite?token=" + token, nil
			},
		},
		authmessages.WithLocale(func(_ context.Context, u auth.UserID) (string, error) {
			return userLocales[u], nil
		}),
		authmessages.WithTitle(testAppTitle),
	)
	if err != nil {
		t.Fatalf("authmessages.New: %v", err)
	}

	type kindCase struct {
		kind      auth.MessageKind
		specKey   string
		secret    bool
		code      string
		token     string
		enSubj    string
		enText    string
		highlight string
	}

	cases := []kindCase{
		{
			kind:      auth.MsgSignInCode,
			specKey:   "auth.sign_in_code",
			secret:    true,
			code:      "SECRET_SIGNIN_654321",
			enSubj:    "Your sign-in code",
			enText:    "Your sign-in code is SECRET_SIGNIN_654321.",
			highlight: "SECRET_SIGNIN_654321",
		},
		{
			kind:      auth.MsgRecoveryCode,
			specKey:   "auth.recovery_code",
			secret:    true,
			code:      "SECRET_RECCODE_918273",
			enSubj:    "Your account recovery code",
			enText:    "Your recovery code is SECRET_RECCODE_918273.",
			highlight: "SECRET_RECCODE_918273",
		},
		{
			kind:      auth.MsgRecoveryLink,
			specKey:   "auth.recovery_link",
			secret:    true,
			token:     "SECRET_RECTOK_tok998877",
			enSubj:    "Reset your password",
			enText:    "Open this link to reset your password: https://confab.example/admin/recover?token=SECRET_RECTOK_tok998877",
			highlight: "https://confab.example/admin/recover?token=SECRET_RECTOK_tok998877",
		},
		{
			kind:      auth.MsgInvitation,
			specKey:   "auth.invitation",
			secret:    true,
			token:     "SECRET_INVTOK_inv112233",
			enSubj:    "You have been invited",
			enText:    "Open this link to accept your invitation and set a password: https://confab.example/admin/invite?token=SECRET_INVTOK_inv112233",
			highlight: "https://confab.example/admin/invite?token=SECRET_INVTOK_inv112233",
		},
		{
			kind:    auth.MsgPasswordChanged,
			specKey: "auth.password_changed",
			secret:  false,
			enSubj:  "Your password was changed",
			enText:  "The password on your account was changed. If this was not you, recover your account at once.",
		},
		{
			kind:    auth.MsgNewDevice,
			specKey: "auth.new_device",
			secret:  false,
			enSubj:  "New sign-in from a device",
			enText:  "A new device was remembered on your account.",
		},
		{
			kind:    auth.MsgFactorAdded,
			specKey: "auth.factor_added",
			secret:  false,
			enSubj:  "A second factor was added",
			enText:  "A new second factor was added to your account.",
		},
		{
			kind:    auth.MsgFactorRemoved,
			specKey: "auth.factor_removed",
			secret:  false,
			enSubj:  "A second factor was removed",
			enText:  "A second factor was removed from your account.",
		},
	}

	ctx := context.Background()
	expires := now.Add(15 * time.Minute)
	var secretMarkers []string

	// Send all 8 kinds in both "en" and "ar" over Email.
	for _, tc := range cases {
		if tc.code != "" {
			secretMarkers = append(secretMarkers, tc.code)
		}
		if tc.token != "" {
			secretMarkers = append(secretMarkers, tc.token)
		}

		for _, loc := range []struct {
			code string
			user auth.UserID
			to   string
		}{
			{code: "en", user: "u-en", to: "ada@confab.example"},
			{code: "ar", user: "u-ar", to: "layla@confab.example"},
		} {
			am := auth.Message{
				Kind:    tc.kind,
				Channel: auth.ChannelEmail,
				To:      loc.to,
				User:    loc.user,
				Code:    tc.code,
				Token:   tc.token,
			}
			if tc.secret {
				am.Expires = expires
			}
			if err := sender.Send(ctx, am); err != nil {
				t.Fatalf("Send(%s, %s): %v", tc.specKey, loc.code, err)
			}
		}
	}

	// Send SMS sign-in codes in en and ar to verify SMS rendering (no Subject/HTML).
	for _, smsCase := range []struct {
		user auth.UserID
		to   string
		code string
	}{
		{user: "u-en", to: "+201012345678", code: "SECRET_SMS_EN_111222"},
		{user: "u-ar", to: "+201087654321", code: "SECRET_SMS_AR_333444"},
	} {
		secretMarkers = append(secretMarkers, smsCase.code)
		err := sender.Send(ctx, auth.Message{
			Kind:    auth.MsgSignInCode,
			Channel: auth.ChannelSMS,
			To:      smsCase.to,
			User:    smsCase.user,
			Code:    smsCase.code,
			Expires: expires,
		})
		if err != nil {
			t.Fatalf("Send SMS (%s): %v", smsCase.user, err)
		}
	}

	// Secret recipients must also be absent from raw bbolt bytes if only secret kinds were sent.
	secretMarkers = append(secretMarkers, "+201012345678", "+201087654321")

	// Before Flush: verify notices are stored in bbolt (records + bodies) and secrets are absent from raw bbolt file bytes.
	var recordsBefore, bodiesBefore int
	err = db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte("messages"))
		if err := root.Bucket([]byte("records")).ForEach(func(_, _ []byte) error {
			recordsBefore++
			return nil
		}); err != nil {
			return err
		}
		return root.Bucket([]byte("bodies")).ForEach(func(_, _ []byte) error {
			bodiesBefore++
			return nil
		})
	})
	if err != nil {
		t.Fatalf("db.View before Flush: %v", err)
	}
	if recordsBefore != 8 || bodiesBefore != 8 {
		t.Fatalf("before Flush: bbolt records=%d bodies=%d, want 8 and 8 (4 notice kinds in en and ar)", recordsBefore, bodiesBefore)
	}

	rawDBBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile(outbox.db) before Flush: %v", err)
	}
	for _, secret := range secretMarkers {
		if bytes.Contains(rawDBBefore, []byte(secret)) {
			t.Fatalf("secret marker %q leaked to outbox.db before Flush!", secret)
		}
	}

	// Before Flush, no messages have been delivered to the transports yet.
	if got := len(emailTr.Sent()); got != 0 {
		t.Fatalf("before Flush: emailTr.Sent() = %d, want 0", got)
	}
	if got := len(smsTr.Sent()); got != 0 {
		t.Fatalf("before Flush: smsTr.Sent() = %d, want 0", got)
	}

	// Flush delivers all queued secret and notice messages.
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// After Flush: verify secret markers are still absent from raw bbolt bytes, and notice bodies were scrubbed.
	rawDBAfter, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("ReadFile(outbox.db) after Flush: %v", err)
	}
	for _, secret := range secretMarkers {
		if bytes.Contains(rawDBAfter, []byte(secret)) {
			t.Fatalf("secret marker %q leaked to outbox.db after Flush!", secret)
		}
	}

	var recordsAfter, bodiesAfter int
	err = db.View(func(tx *bbolt.Tx) error {
		root := tx.Bucket([]byte("messages"))
		if err := root.Bucket([]byte("records")).ForEach(func(_, _ []byte) error {
			recordsAfter++
			return nil
		}); err != nil {
			return err
		}
		return root.Bucket([]byte("bodies")).ForEach(func(_, _ []byte) error {
			bodiesAfter++
			return nil
		})
	})
	if err != nil {
		t.Fatalf("db.View after Flush: %v", err)
	}
	if recordsAfter != 8 || bodiesAfter != 0 {
		t.Fatalf("after Flush: bbolt records=%d bodies=%d, want 8 and 0", recordsAfter, bodiesAfter)
	}

	// Verify all 16 Email envelopes.
	emails := emailTr.Sent()
	if len(emails) != 16 {
		t.Fatalf("emailTr.Sent() = %d, want 16", len(emails))
	}
	byKeyAndLocale := make(map[string]messages.Envelope, len(emails))
	for _, env := range emails {
		byKeyAndLocale[env.Kind+"|"+env.To.Locale] = env
	}

	for _, tc := range cases {
		// English email
		enEnv, ok := byKeyAndLocale[tc.specKey+"|en"]
		if !ok {
			t.Fatalf("missing English email envelope for kind %s", tc.specKey)
		}
		if enEnv.To.Address != "ada@confab.example" || enEnv.To.Channel != messages.Email {
			t.Errorf("en %s To = %+v", tc.specKey, enEnv.To)
		}
		if enEnv.Subject != tc.enSubj {
			t.Errorf("en %s Subject = %q, want %q", tc.specKey, enEnv.Subject, tc.enSubj)
		}
		if enEnv.Text != tc.enText {
			t.Errorf("en %s Text = %q, want %q", tc.specKey, enEnv.Text, tc.enText)
		}
		if !strings.Contains(enEnv.HTML, `<html lang="en" dir="ltr">`) || !strings.Contains(enEnv.HTML, `<body dir="ltr"`) {
			t.Errorf("en %s HTML missing LTR lang/dir: %s", tc.specKey, enEnv.HTML)
		}
		if !strings.Contains(enEnv.HTML, ">Confab</div>") {
			t.Errorf("en %s HTML missing brand title Confab: %s", tc.specKey, enEnv.HTML)
		}
		if tc.highlight != "" {
			if !strings.Contains(enEnv.HTML, `<div dir="ltr"`) || !strings.Contains(enEnv.HTML, tc.highlight) {
				t.Errorf("en %s HTML missing highlight %q: %s", tc.specKey, tc.highlight, enEnv.HTML)
			}
		}
		if tc.secret {
			if !enEnv.NotAfter.Equal(expires) {
				t.Errorf("en %s NotAfter = %v, want %v", tc.specKey, enEnv.NotAfter, expires)
			}
		} else {
			if !enEnv.NotAfter.IsZero() {
				t.Errorf("en %s notice NotAfter = %v, want zero", tc.specKey, enEnv.NotAfter)
			}
		}

		// Arabic email
		arEnv, ok := byKeyAndLocale[tc.specKey+"|ar"]
		if !ok {
			t.Fatalf("missing Arabic email envelope for kind %s", tc.specKey)
		}
		if arEnv.To.Address != "layla@confab.example" || arEnv.To.Channel != messages.Email {
			t.Errorf("ar %s To = %+v", tc.specKey, arEnv.To)
		}
		if arEnv.Subject != testtext.Arabic(tc.enSubj) {
			t.Errorf("ar %s Subject = %q, want %q", tc.specKey, arEnv.Subject, testtext.Arabic(tc.enSubj))
		}
		// The code or link stays as it is; an empty one is found at the start.
		before, after, _ := strings.Cut(tc.enText, tc.highlight)
		if want := testtext.Arabic(before) + tc.highlight + testtext.Arabic(after); arEnv.Text != want {
			t.Errorf("ar %s Text = %q, want %q", tc.specKey, arEnv.Text, want)
		}
		if !strings.Contains(arEnv.HTML, `<html lang="ar" dir="rtl">`) || !strings.Contains(arEnv.HTML, `<body dir="rtl"`) {
			t.Errorf("ar %s HTML missing RTL lang/dir: %s", tc.specKey, arEnv.HTML)
		}
		if !strings.Contains(arEnv.HTML, ">"+testtext.Arabic("Confab")+"</div>") {
			t.Errorf("ar %s HTML missing translated brand title: %s", tc.specKey, arEnv.HTML)
		}
		if tc.highlight != "" {
			if !strings.Contains(arEnv.HTML, `<div dir="ltr"`) || !strings.Contains(arEnv.HTML, tc.highlight) {
				t.Errorf("ar %s HTML missing LTR highlight %q: %s", tc.specKey, tc.highlight, arEnv.HTML)
			}
		}
	}

	// Verify the 2 SMS envelopes: no Subject, no HTML.
	smsEnvs := smsTr.Sent()
	if len(smsEnvs) != 2 {
		t.Fatalf("smsTr.Sent() = %d, want 2", len(smsEnvs))
	}
	for _, env := range smsEnvs {
		if env.Subject != "" || env.HTML != "" {
			t.Errorf("SMS envelope has non-empty Subject=%q or HTML=%q", env.Subject, env.HTML)
		}
	}
	if smsEnvs[0].Text != "Your sign-in code is SECRET_SMS_EN_111222." {
		t.Errorf("en SMS Text = %q", smsEnvs[0].Text)
	}
	if smsEnvs[1].Text != testtext.Arabic("Your sign-in code is ")+"SECRET_SMS_AR_333444." {
		t.Errorf("ar SMS Text = %q", smsEnvs[1].Text)
	}
}

func TestNilLinkBuilderErrors(t *testing.T) {
	tr := setupTranslator(t)
	now := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	m, _, _, emailTr, _ := setupMessages(t, tr, now)

	// Nil Links.Recovery and Links.Invitation are allowed at New.
	sender, err := authmessages.New(m, authmessages.Links{})
	if err != nil {
		t.Fatalf("authmessages.New with nil Links functions failed: %v", err)
	}

	ctx := context.Background()
	expires := now.Add(15 * time.Minute)

	// Sending MsgRecoveryLink fails with ErrMissingLinkBuilder.
	err = sender.Send(ctx, auth.Message{
		Kind:    auth.MsgRecoveryLink,
		Channel: auth.ChannelEmail,
		To:      "ada@confab.example",
		Token:   "tok-1",
		Expires: expires,
	})
	if !errors.Is(err, authmessages.ErrMissingLinkBuilder) {
		t.Fatalf("Send(MsgRecoveryLink) error = %v, want ErrMissingLinkBuilder", err)
	}
	if got := errors.KindOf(err); got != errors.Internal {
		t.Errorf("KindOf(ErrMissingLinkBuilder) = %v, want errors.Internal", got)
	}

	// Sending MsgInvitation fails with ErrMissingLinkBuilder.
	err = sender.Send(ctx, auth.Message{
		Kind:    auth.MsgInvitation,
		Channel: auth.ChannelEmail,
		To:      "ada@confab.example",
		Token:   "tok-2",
		Expires: expires,
	})
	if !errors.Is(err, authmessages.ErrMissingLinkBuilder) {
		t.Fatalf("Send(MsgInvitation) error = %v, want ErrMissingLinkBuilder", err)
	}

	// Sending other kinds (e.g. MsgSignInCode) still succeeds without link builders.
	err = sender.Send(ctx, auth.Message{
		Kind:    auth.MsgSignInCode,
		Channel: auth.ChannelEmail,
		To:      "ada@confab.example",
		Code:    "123456",
		Expires: expires,
	})
	if err != nil {
		t.Fatalf("Send(MsgSignInCode) with nil Links failed: %v", err)
	}
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	sent := emailTr.Sent()
	if len(sent) != 1 {
		t.Fatalf("emailTr.Sent() = %d, want 1", len(sent))
	}
	// Because WithTitle was omitted, the brand header line must be absent.
	if strings.Contains(sent[0].HTML, "Confab") || strings.Contains(sent[0].HTML, "margin-bottom:12px") {
		t.Errorf("HTML without WithTitle unexpectedly rendered brand header: %s", sent[0].HTML)
	}
}

func TestLocaleFallbackOrder(t *testing.T) {
	tr := setupTranslator(t)
	now := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	m, _, _, emailTr, _ := setupMessages(t, tr, now)

	var localeCalls int
	var lastLookupUser auth.UserID
	userLocales := map[auth.UserID]string{
		"u-ar":    "ar",
		"u-empty": "",
	}

	sender, err := authmessages.New(
		m,
		authmessages.Links{},
		authmessages.WithLocale(func(_ context.Context, u auth.UserID) (string, error) {
			localeCalls++
			lastLookupUser = u
			return userLocales[u], nil
		}),
	)
	if err != nil {
		t.Fatalf("authmessages.New: %v", err)
	}

	enCtx := i18ntest.Context(t, tr, "en")
	arCtx := i18ntest.Context(t, tr, "ar")
	bareCtx := context.Background()

	// 1. User != "" and WithLocale returns "ar" -> overrides "en" in request context.
	localeCalls = 0
	if err := sender.Send(enCtx, auth.Message{
		Kind:    auth.MsgNewDevice,
		Channel: auth.ChannelEmail,
		To:      "u1@confab.example",
		User:    "u-ar",
	}); err != nil {
		t.Fatalf("case 1 Send: %v", err)
	}
	if localeCalls != 1 || lastLookupUser != "u-ar" {
		t.Fatalf("case 1 localeCalls=%d user=%q, want 1 and u-ar", localeCalls, lastLookupUser)
	}

	// 2. User == "" -> WithLocale is NOT called; falls back to i18n.Code(ctx) ("ar").
	localeCalls = 0
	if err := sender.Send(arCtx, auth.Message{
		Kind:    auth.MsgNewDevice,
		Channel: auth.ChannelEmail,
		To:      "u2@confab.example",
		User:    "",
	}); err != nil {
		t.Fatalf("case 2 Send: %v", err)
	}
	if localeCalls != 0 {
		t.Fatalf("case 2 WithLocale was called %d times when Message.User == \"\", want 0", localeCalls)
	}

	// 3. User != "" and WithLocale returns "" -> falls back to i18n.Code(ctx) ("ar").
	localeCalls = 0
	if err := sender.Send(arCtx, auth.Message{
		Kind:    auth.MsgNewDevice,
		Channel: auth.ChannelEmail,
		To:      "u3@confab.example",
		User:    "u-empty",
	}); err != nil {
		t.Fatalf("case 3 Send: %v", err)
	}
	if localeCalls != 1 {
		t.Fatalf("case 3 localeCalls=%d, want 1", localeCalls)
	}

	// 4. User != "", WithLocale returns "", and ctx has no locale -> falls back to translator's default ("en").
	localeCalls = 0
	if err := sender.Send(bareCtx, auth.Message{
		Kind:    auth.MsgNewDevice,
		Channel: auth.ChannelEmail,
		To:      "u4@confab.example",
		User:    "u-empty",
	}); err != nil {
		t.Fatalf("case 4 Send: %v", err)
	}
	if localeCalls != 1 {
		t.Fatalf("case 4 localeCalls=%d, want 1", localeCalls)
	}

	if err := m.Flush(bareCtx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	sent := emailTr.Sent()
	if len(sent) != 4 {
		t.Fatalf("emailTr.Sent() = %d, want 4", len(sent))
	}
	byAddr := make(map[string]messages.Envelope, len(sent))
	for _, env := range sent {
		byAddr[env.To.Address] = env
	}

	if got := byAddr["u1@confab.example"].Subject; got != testtext.Arabic("New sign-in from a device") {
		t.Errorf("case 1 Subject = %q, want Arabic", got)
	}
	if got := byAddr["u2@confab.example"].Subject; got != testtext.Arabic("New sign-in from a device") {
		t.Errorf("case 2 Subject = %q, want Arabic from ctx", got)
	}
	if got := byAddr["u3@confab.example"].Subject; got != testtext.Arabic("New sign-in from a device") {
		t.Errorf("case 3 Subject = %q, want Arabic from ctx fallback", got)
	}
	if got := byAddr["u4@confab.example"].Subject; got != "New sign-in from a device" {
		t.Errorf("case 4 Subject = %q, want English from translator default", got)
	}
}

func TestNewAndSendValidationErrors(t *testing.T) {
	if _, err := authmessages.New(nil, authmessages.Links{}); err == nil {
		t.Fatalf("authmessages.New(nil, ...) succeeded, want error")
	}

	tr := setupTranslator(t)
	now := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	m, _, _, _, _ := setupMessages(t, tr, now)

	linkErr := errors.New("link builder failed")
	locErr := errors.New("locale lookup failed")
	sender, err := authmessages.New(
		m,
		authmessages.Links{
			Recovery: func(_ context.Context, _ string) (string, error) {
				return "", linkErr
			},
			Invitation: func(_ context.Context, _ string) (string, error) {
				return "", linkErr
			},
		},
		authmessages.WithLocale(func(_ context.Context, u auth.UserID) (string, error) {
			if u == "u-err" {
				return "", locErr
			}
			return "en", nil
		}),
	)
	if err != nil {
		t.Fatalf("authmessages.New: %v", err)
	}

	ctx := context.Background()

	// Unknown channel
	if err := sender.Send(ctx, auth.Message{Kind: auth.MsgNewDevice, Channel: auth.Channel(99), To: "ada@confab.example"}); err == nil {
		t.Errorf("Send with unknown channel succeeded, want error")
	}

	// Unknown message kind
	if err := sender.Send(ctx, auth.Message{Kind: auth.MessageKind(99), Channel: auth.ChannelEmail, To: "ada@confab.example"}); err == nil {
		t.Errorf("Send with unknown kind succeeded, want error")
	}

	// Locale lookup error propagates
	if err := sender.Send(ctx, auth.Message{Kind: auth.MsgNewDevice, Channel: auth.ChannelEmail, To: "ada@confab.example", User: "u-err"}); !errors.Is(err, locErr) {
		t.Errorf("Send with failing locale returned %v, want %v", err, locErr)
	}

	// Link builder error propagates
	if err := sender.Send(ctx, auth.Message{Kind: auth.MsgRecoveryLink, Channel: auth.ChannelEmail, To: "ada@confab.example", Token: "t", Expires: now.Add(time.Minute)}); !errors.Is(err, linkErr) {
		t.Errorf("Send with failing Recovery link builder returned %v, want %v", err, linkErr)
	}
	if err := sender.Send(ctx, auth.Message{Kind: auth.MsgInvitation, Channel: auth.ChannelEmail, To: "ada@confab.example", Token: "t", Expires: now.Add(time.Minute)}); !errors.Is(err, linkErr) {
		t.Errorf("Send with failing Invitation link builder returned %v, want %v", err, linkErr)
	}
}

// A6 (Confab F58): the message is tagged with the user's id, which reaches
// the Record and the Recorder's events; an id the tag rules refuse sends
// untagged, so the code still arrives.
func TestUserIDIsTheMessagesSubject(t *testing.T) {
	tr := setupTranslator(t)
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	dbPath := filepath.Join(t.TempDir(), "outbox.db")
	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var mu sync.Mutex
	var events []messages.Event
	m, err := messages.New(db, testConfig{}, tr,
		messages.WithClock(func() time.Time { return now }),
		messages.WithTransport(messages.Email, &recordingTransport{}),
		messages.WithRecorder(messages.RecorderFunc(func(_ context.Context, e messages.Event) {
			mu.Lock()
			events = append(events, e)
			mu.Unlock()
		})),
	)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := authmessages.New(m, authmessages.Links{})
	if err != nil {
		t.Fatal(err)
	}
	long := auth.UserID(strings.Repeat("u", messages.MaxSubject+1))
	for _, u := range []auth.UserID{"u-ada", long} {
		if err := sender.Send(context.Background(), auth.Message{
			Kind: auth.MsgSignInCode, Channel: auth.ChannelEmail, To: "ada@example.org", User: u,
			Code: "123456", Expires: now.Add(10 * time.Minute),
		}); err != nil {
			t.Fatalf("Send for %.12q: %v", u, err)
		}
	}
	if err := m.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2 sent", events)
	}
	subjects := map[string]bool{}
	for _, e := range events {
		if e.State != messages.Sent {
			t.Errorf("event %+v isn't Sent", e)
		}
		subjects[e.Subject] = true
	}
	if !subjects["u-ada"] || !subjects[""] || len(subjects) != 2 {
		t.Errorf("event subjects = %v, want the user id for u-ada and none for the id that fails the tag rules", subjects)
	}
}

// WithDeliver's Sender waits for the transport and returns its answer; the other
// one queues, and learns nothing of it.
func TestWithDeliver(t *testing.T) {
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	db, err := bbolt.Open(filepath.Join(t.TempDir(), "outbox.db"), 0o600, &bbolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var got []messages.Envelope
	var answer error
	m, err := messages.New(db, testConfig{}, nil,
		messages.WithClock(func() time.Time { return now }),
		messages.WithTransport(messages.Email, messages.TransportFunc(func(_ context.Context, e messages.Envelope) error {
			got = append(got, e)
			return answer
		})))
	if err != nil {
		t.Fatal(err)
	}
	links := authmessages.Links{Recovery: func(_ context.Context, token string) (string, error) {
		return "https://shop.example/recover?token=" + token, nil
	}}
	waits, err := authmessages.New(m, links, authmessages.WithDeliver())
	if err != nil {
		t.Fatal(err)
	}
	am := auth.Message{Kind: auth.MsgRecoveryLink, Channel: auth.ChannelEmail, To: "ada@shop.example", User: "u-ada", Token: "t-1", Expires: now.Add(time.Hour)}
	if err := waits.Send(t.Context(), am); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !strings.Contains(got[0].Text, "token=t-1") {
		t.Fatalf("delivered %+v", got)
	}
	gone := errors.New("no such mailbox")
	answer = messages.Undeliverable(gone)
	if err := waits.Send(t.Context(), am); !errors.Is(err, gone) || !messages.IsUndeliverable(err) {
		t.Errorf("Send = %v, want the transport's answer", err)
	}
	// A kind or a channel that this package doesn't know won't be known at the next try.
	for _, odd := range []auth.Message{{Kind: 99, Channel: auth.ChannelEmail, To: am.To}, {Kind: am.Kind, Channel: 99, To: am.To}} {
		if err := waits.Send(t.Context(), odd); err == nil || !messages.IsPermanent(err) {
			t.Errorf("Send of kind %v on channel %v = %v, want it Permanent", odd.Kind, odd.Channel, err)
		}
	}
	// A user id that can't be a tag still sends, once.
	answer, got = nil, nil
	am.User = auth.UserID(strings.Repeat("u", messages.MaxSubject+1))
	if err := waits.Send(t.Context(), am); err != nil || len(got) != 1 {
		t.Errorf("Send with a long user id = %v, %d envelopes", err, len(got))
	}

	queues, err := authmessages.New(m, links)
	if err != nil {
		t.Fatal(err)
	}
	answer, got = messages.Undeliverable(gone), nil
	if err := queues.Send(t.Context(), am); err != nil || len(got) != 0 {
		t.Errorf("the queueing Sender = %v, %d envelopes before Flush", err, len(got))
	}
}
