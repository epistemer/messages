package s3authmessages

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/auth"
	"github.com/epistemer/i18n"
	"github.com/epistemer/i18n/i18ntest"
	"go.etcd.io/bbolt"
)

var arabicTranslations = map[string]string{
	"branding.title":                          "كونفاب",
	"messages.auth.sign_in_code.subject":      "رمز تسجيل الدخول الخاص بك",
	"messages.auth.sign_in_code.text":         "رمز تسجيل الدخول الخاص بك هو %s.",
	"messages.auth.recovery_code.subject":     "رمز استعادة الحساب الخاص بك",
	"messages.auth.recovery_code.text":        "رمز استعادة الحساب الخاص بك هو %s.",
	"messages.auth.recovery_link.subject":     "إعادة تعيين كلمة المرور",
	"messages.auth.recovery_link.text":        "افتح هذا الرابط لإعادة تعيين كلمة المرور: %s",
	"messages.auth.invitation.subject":        "لقد تمت دعوتك",
	"messages.auth.invitation.text":           "افتح هذا الرابط لقبول الدعوة وتعيين كلمة مرور: %s",
	"messages.auth.password_changed.subject":  "تم تغيير كلمة المرور الخاصة بك",
	"messages.auth.password_changed.text":     "تم تغيير كلمة المرور في حسابك. إذا لم تكن أنت، استعد حسابك فورًا.",
	"messages.auth.new_device.subject":        "تسجيل دخول جديد من جهاز",
	"messages.auth.new_device.text":           "تم تذكر جهاز جديد في حسابك.",
	"messages.auth.factor_added.subject":      "تمت إضافة عامل تحقق ثانٍ",
	"messages.auth.factor_added.text":         "تمت إضافة عامل تحقق ثانٍ جديد إلى حسابك.",
	"messages.auth.factor_removed.subject":    "تمت إزالة عامل تحقق ثانٍ",
	"messages.auth.factor_removed.text":       "تمت إزالة عامل تحقق ثانٍ من حسابك.",
}

func setupTranslator(t *testing.T) *i18n.Translator {
	t.Helper()
	tr := i18ntest.New(t, i18n.Locale{Code: "en", NativeName: "English", FlagCode: "gb"})
	ar := i18n.Locale{Code: "ar", NativeName: "العربية", FlagCode: "eg", RTL: true}
	if err := tr.CreateLocale(ar); err != nil {
		t.Fatalf("CreateLocale(ar): %v", err)
	}
	for k, v := range arabicTranslations {
		if err := tr.Set("ar", k, v); err != nil {
			t.Fatalf("tr.Set(ar, %s): %v", k, err)
		}
	}
	return tr
}

type parsedEML struct {
	RawSubject string
	Subject    string
	MessageID  string
	From       string
	To         string
	Text       string
	HTML       string
}

func parseEMLFile(t *testing.T, path string) parsedEML {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("mail.ReadMessage(%s): %v", path, err)
	}
	rawSubj := msg.Header.Get("Subject")
	dec := new(mime.WordDecoder)
	subj, err := dec.DecodeHeader(rawSubj)
	if err != nil {
		t.Fatalf("DecodeHeader(%q): %v", rawSubj, err)
	}

	ct, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	if ct != "multipart/alternative" {
		t.Fatalf("expected multipart/alternative, got %q", ct)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var out parsedEML
	out.RawSubject = rawSubj
	out.Subject = subj
	out.MessageID = msg.Header.Get("Message-ID")
	out.From = msg.Header.Get("From")
	out.To = msg.Header.Get("To")

	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("NextPart: %v", err)
		}
		pct, _, err := mime.ParseMediaType(p.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("part ParseMediaType: %v", err)
		}
		var r io.Reader = p
		if strings.EqualFold(p.Header.Get("Content-Transfer-Encoding"), "quoted-printable") {
			r = quotedprintable.NewReader(p)
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll part: %v", err)
		}
		switch pct {
		case "text/plain":
			out.Text = string(b)
		case "text/html":
			out.HTML = string(b)
		}
	}
	return out
}

func TestAllEightKindsEnAndAr(t *testing.T) {
	tr := setupTranslator(t)
	now := time.Date(2026, 11, 29, 19, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	tmpRoot := t.TempDir()
	outboxDBPath := filepath.Join(tmpRoot, "outbox.db")
	dirPath := filepath.Join(tmpRoot, "dir-outbox")

	db, err := bbolt.Open(outboxDBPath, 0o600, nil)
	if err != nil {
		t.Fatalf("bbolt.Open: %v", err)
	}
	defer db.Close()

	dirTransport := &DirTransport{Path: dirPath, Now: clock}
	m, err := NewMessages(
		db,
		tr,
		SenderAddr{Name: "Confab", Address: "noreply@confab.example"},
		"confab.example",
		clock,
		map[Channel]Transport{
			Email: dirTransport,
			SMS:   dirTransport,
		},
	)
	if err != nil {
		t.Fatalf("NewMessages: %v", err)
	}

	userLocales := map[auth.UserID]string{
		"u-en": "en",
		"u-ar": "ar",
	}

	sender, err := New(
		m,
		Links{
			Recovery: func(_ context.Context, token string) (string, error) {
				return "https://confab.example/admin/recover?token=" + token, nil
			},
			Invitation: func(_ context.Context, token string) (string, error) {
				return "https://confab.example/admin/invite?token=" + token, nil
			},
		},
		func(_ context.Context, u auth.UserID) (string, error) {
			return userLocales[u], nil
		},
	)
	if err != nil {
		t.Fatalf("authmessages.New: %v", err)
	}

	type kindCase struct {
		kind       auth.MessageKind
		name       string
		secret     bool
		code       string
		token      string
		enSubj     string
		arSubj     string
		expectBody string
	}

	cases := []kindCase{
		{
			kind:       auth.MsgSignInCode,
			name:       "sign_in_code",
			secret:     true,
			code:       "SECRET_SIGNIN_654321",
			enSubj:     "Your sign-in code",
			arSubj:     "رمز تسجيل الدخول الخاص بك",
			expectBody: "SECRET_SIGNIN_654321",
		},
		{
			kind:       auth.MsgRecoveryCode,
			name:       "recovery_code",
			secret:     true,
			code:       "SECRET_RECCODE_918273",
			enSubj:     "Your account recovery code",
			arSubj:     "رمز استعادة الحساب الخاص بك",
			expectBody: "SECRET_RECCODE_918273",
		},
		{
			kind:       auth.MsgRecoveryLink,
			name:       "recovery_link",
			secret:     true,
			token:      "SECRET_RECTOK_tok998877",
			enSubj:     "Reset your password",
			arSubj:     "إعادة تعيين كلمة المرور",
			expectBody: "https://confab.example/admin/recover?token=SECRET_RECTOK_tok998877",
		},
		{
			kind:       auth.MsgInvitation,
			name:       "invitation",
			secret:     true,
			token:      "SECRET_INVTOK_inv112233",
			enSubj:     "You have been invited",
			arSubj:     "لقد تمت دعوتك",
			expectBody: "https://confab.example/admin/invite?token=SECRET_INVTOK_inv112233",
		},
		{
			kind:   auth.MsgPasswordChanged,
			name:   "password_changed",
			secret: false,
			enSubj: "Your password was changed",
			arSubj: "تم تغيير كلمة المرور الخاصة بك",
		},
		{
			kind:   auth.MsgNewDevice,
			name:   "new_device",
			secret: false,
			enSubj: "New sign-in from a device",
			arSubj: "تسجيل دخول جديد من جهاز",
		},
		{
			kind:   auth.MsgFactorAdded,
			name:   "factor_added",
			secret: false,
			enSubj: "A second factor was added",
			arSubj: "تمت إضافة عامل تحقق ثانٍ",
		},
		{
			kind:   auth.MsgFactorRemoved,
			name:   "factor_removed",
			secret: false,
			enSubj: "A second factor was removed",
			arSubj: "تمت إزالة عامل تحقق ثانٍ",
		},
	}

	ctx := context.Background()
	var secretMarkers []string

	// Send all 8 kinds in both "en" and "ar" over Email, plus an SMS code in "en" and "ar"
	// to verify .txt rendering on the dir transport.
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
				am.Expires = now.Add(15 * time.Minute)
			}
			if err := sender.Send(ctx, am); err != nil {
				t.Fatalf("Send(%s, %s): %v", tc.name, loc.code, err)
			}
		}
	}

	// Also send one SMS sign-in code in en and ar to verify .txt files.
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
			Expires: now.Add(5 * time.Minute),
		})
		if err != nil {
			t.Fatalf("Send SMS (%s): %v", smsCase.user, err)
		}
	}

	// Assert before Flush: no secret marker exists in bbolt outbox.db raw bytes!
	rawDBBefore, err := os.ReadFile(outboxDBPath)
	if err != nil {
		t.Fatalf("ReadFile(outbox.db) before flush: %v", err)
	}
	for _, secret := range secretMarkers {
		if bytes.Contains(rawDBBefore, []byte(secret)) {
			t.Fatalf("secret marker %q leaked to outbox.db before Flush!", secret)
		}
	}

	// Flush all queued messages to the dir transport.
	if err := m.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Assert after Flush: no secret marker exists in bbolt outbox.db raw bytes.
	rawDBAfter, err := os.ReadFile(outboxDBPath)
	if err != nil {
		t.Fatalf("ReadFile(outbox.db) after flush: %v", err)
	}
	for _, secret := range secretMarkers {
		if bytes.Contains(rawDBAfter, []byte(secret)) {
			t.Fatalf("secret marker %q leaked to outbox.db after Flush!", secret)
		}
	}

	// Inspect every file in tmpRoot to verify:
	// 1. All 16 .eml files and 2 .txt files exist in dir-outbox with mode 0600.
	// 2. No file outside dir-outbox contains any secret marker.
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dirPath, err)
	}
	var emlFiles, txtFiles []string
	for _, entry := range entries {
		full := filepath.Join(dirPath, entry.Name())
		info, err := entry.Info()
		if err != nil {
			t.Fatalf("Info(%s): %v", full, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("file %s mode = %04o, want 0600", full, perm)
		}
		switch filepath.Ext(entry.Name()) {
		case ".eml":
			emlFiles = append(emlFiles, full)
		case ".txt":
			txtFiles = append(txtFiles, full)
		default:
			t.Errorf("unexpected file in dir transport: %s", full)
		}
	}
	if len(emlFiles) != 16 {
		t.Fatalf("got %d .eml files, want 16", len(emlFiles))
	}
	if len(txtFiles) != 2 {
		t.Fatalf("got %d .txt files, want 2", len(txtFiles))
	}

	// Verify that no file outside dirPath under tmpRoot holds any secret body.
	err = filepath.Walk(tmpRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		if filepath.Dir(path) == dirPath {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, secret := range secretMarkers {
			if bytes.Contains(data, []byte(secret)) {
				t.Errorf("secret %q found outside dir transport in %s", secret, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("filepath.Walk: %v", err)
	}

	// Parse all 16 .eml files and index them by (To, Subject).
	byRecipientSubj := make(map[string]parsedEML)
	for _, f := range emlFiles {
		p := parseEMLFile(t, f)
		key := p.To + "|" + p.Subject
		byRecipientSubj[key] = p
	}

	for _, tc := range cases {
		// Check English email
		enKey := "<ada@confab.example>|" + tc.enSubj
		enEML, ok := byRecipientSubj[enKey]
		if !ok {
			t.Fatalf("missing English .eml for kind %s (subject %q)", tc.name, tc.enSubj)
		}
		if !strings.Contains(enEML.HTML, `lang="en"`) || !strings.Contains(enEML.HTML, `dir="ltr"`) {
			t.Errorf("English HTML for %s missing lang=\"en\" dir=\"ltr\": %s", tc.name, enEML.HTML)
		}
		if !strings.Contains(enEML.HTML, "Confab") {
			t.Errorf("English HTML for %s missing branding title Confab", tc.name)
		}
		if tc.expectBody != "" {
			if !strings.Contains(enEML.Text, tc.expectBody) {
				t.Errorf("English Text for %s missing %q: %q", tc.name, tc.expectBody, enEML.Text)
			}
			if !strings.Contains(enEML.HTML, tc.expectBody) {
				t.Errorf("English HTML for %s missing %q: %q", tc.name, tc.expectBody, enEML.HTML)
			}
		}

		// Check Arabic email
		arKey := "<layla@confab.example>|" + tc.arSubj
		arEML, ok := byRecipientSubj[arKey]
		if !ok {
			t.Fatalf("missing Arabic .eml for kind %s (subject %q)", tc.name, tc.arSubj)
		}
		if !strings.HasPrefix(arEML.RawSubject, "=?utf-8?q?") {
			t.Errorf("Arabic raw Subject for %s not RFC 2047 Q-encoded: %q", tc.name, arEML.RawSubject)
		}
		if !strings.Contains(arEML.HTML, `lang="ar"`) || !strings.Contains(arEML.HTML, `dir="rtl"`) {
			t.Errorf("Arabic HTML for %s missing lang=\"ar\" dir=\"rtl\": %s", tc.name, arEML.HTML)
		}
		if !strings.Contains(arEML.HTML, "كونفاب") {
			t.Errorf("Arabic HTML for %s missing translated branding title كونفاب", tc.name)
		}
		if tc.expectBody != "" {
			if !strings.Contains(arEML.Text, tc.expectBody) {
				t.Errorf("Arabic Text for %s missing %q: %q", tc.name, tc.expectBody, arEML.Text)
			}
			if !strings.Contains(arEML.HTML, tc.expectBody) {
				t.Errorf("Arabic HTML for %s missing %q: %q", tc.name, tc.expectBody, arEML.HTML)
			}
		}
	}

	// Verify the 2 SMS .txt files.
	var smsContents []string
	for _, f := range txtFiles {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", f, err)
		}
		smsContents = append(smsContents, string(b))
	}
	joinedSMS := strings.Join(smsContents, "\n")
	if !strings.Contains(joinedSMS, "Your sign-in code is SECRET_SMS_EN_111222.") {
		t.Errorf("missing English SMS text in %q", joinedSMS)
	}
	if !strings.Contains(joinedSMS, "رمز تسجيل الدخول الخاص بك هو SECRET_SMS_AR_333444.") {
		t.Errorf("missing Arabic SMS text in %q", joinedSMS)
	}

	// Verify outbox bbolt records: only the 4 non-secret notices (in en and ar = 8 records)
	// should be persisted in the bbolt records bucket. The 10 secret messages (4 kinds * 2 + 2 SMS)
	// live only in memory.
	var bboltRecords int
	err = db.View(func(tx *bbolt.Tx) error {
		rb := tx.Bucket(topBucket).Bucket(recordsBucket)
		return rb.ForEach(func(k, v []byte) error {
			bboltRecords++
			return nil
		})
	})
	if err != nil {
		t.Fatalf("db.View records: %v", err)
	}
	if bboltRecords != 8 {
		t.Errorf("bbolt records count = %d, want 8 (only non-secret notices)", bboltRecords)
	}
}
