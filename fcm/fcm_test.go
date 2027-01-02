package fcm

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	stderrors "errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/errors"
	"github.com/epistemer/messages"
)

type config struct{ key cfgx.Secret }

func (c config) MessagesFCMKey() cfgx.Secret { return c.key }

var private = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

func inPEM(t *testing.T, key any) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// keyFile is a key file as Firebase gives it, with some of its members changed.
func keyFile(t *testing.T, change map[string]any) cfgx.Secret {
	t.Helper()
	file := map[string]any{"type": "service_account", "project_id": "demo-project-1", "private_key_id": "k1", "private_key": inPEM(t, private()),
		"client_email": "push@demo-project-1.iam.gserviceaccount.com", "client_id": "1", "token_uri": "https://elsewhere.example/token"}
	for k, v := range change {
		file[k] = v
	}
	b, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	return cfgx.NewSecret(string(b))
}

// google answers the two calls of a Transport, and keeps what they were.
type google struct {
	t      *testing.T
	now    time.Time
	tokens int // access tokens given
	sent   []map[string]any
	paths  []string
	auth   []string
	// answers are the answers to the next sends; with none left, a send succeeds.
	answers []reply
	refuse  *reply // of the token call
}

type reply struct {
	status int
	body   string
	header map[string]string
}

func (g *google) RoundTrip(r *http.Request) (*http.Response, error) {
	g.t.Helper()
	give := func(a reply) (*http.Response, error) {
		h := http.Header{}
		for k, v := range a.header {
			h.Set(k, v)
		}
		return &http.Response{StatusCode: a.status, Header: h, Body: io.NopCloser(strings.NewReader(a.body)), Request: r}, nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	switch r.URL.Host {
	case "oauth2.googleapis.com":
		if g.refuse != nil {
			return give(*g.refuse)
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if err := r.ParseForm(); err != nil {
			g.t.Error(err)
		}
		g.claim(r.PostForm.Get("grant_type"), r.PostForm.Get("assertion"))
		g.tokens++
		return give(reply{status: 200, body: `{"access_token":"at-` + string(rune('0'+g.tokens)) + `","expires_in":3599,"token_type":"Bearer"}`})
	case "fcm.googleapis.com":
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			g.t.Error(err)
		}
		g.sent, g.paths, g.auth = append(g.sent, m), append(g.paths, r.Method+" "+r.URL.String()), append(g.auth, r.Header.Get("Authorization"))
		if len(g.answers) > 0 {
			a := g.answers[0]
			g.answers = g.answers[1:]
			return give(a)
		}
		return give(reply{status: 200, body: `{"name":"projects/demo-project-1/messages/1"}`})
	}
	g.t.Errorf("a call to %s", r.URL)
	return nil, stderrors.New("no such host")
}

// claim checks a signed claim as Google does.
func (g *google) claim(grant, signed string) {
	g.t.Helper()
	parts := strings.Split(signed, ".")
	if grant != "urn:ietf:params:oauth:grant-type:jwt-bearer" || len(parts) != 3 {
		g.t.Fatalf("grant %q, claim %q", grant, signed)
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		g.t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&private().PublicKey, crypto.SHA256, sum[:], signature); err != nil {
		g.t.Error(err)
	}
	var claims struct {
		Iss, Scope, Aud string
		Iat, Exp        int64
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		g.t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		g.t.Fatal(err)
	}
	if claims.Iss != "push@demo-project-1.iam.gserviceaccount.com" || claims.Scope != "https://www.googleapis.com/auth/firebase.messaging" ||
		claims.Aud != "https://oauth2.googleapis.com/token" || claims.Iat != g.now.Unix() || claims.Exp != g.now.Add(time.Hour).Unix() {
		g.t.Errorf("claims %+v", claims)
	}
}

func transport(t *testing.T, opts ...Option) (*Transport, *google) {
	t.Helper()
	g := &google{t: t, now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	tr, err := New(config{keyFile(t, nil)}, append([]Option{WithHTTPClient(&http.Client{Transport: g})}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	tr.now = func() time.Time { return g.now }
	return tr, g
}

func to(address string) messages.Envelope {
	return messages.Envelope{ID: "0123456789abcdef0123456789abcdef", Kind: "test", To: messages.Recipient{Channel: messages.Push, Address: address},
		Subject: "Accepted", Text: "Your application was accepted.", Data: map[string]string{"type": "application"}, Attempt: 1}
}

func TestAMessageGoesToOneDevice(t *testing.T) {
	tr, g := transport(t)
	e := to("device-1")
	if err := tr.Deliver(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	e.NotAfter = g.now.Add(90 * time.Minute)
	if err := tr.Deliver(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	e.NotAfter = g.now.Add(365 * 24 * time.Hour)
	if err := tr.Deliver(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	if g.paths[0] != "POST https://fcm.googleapis.com/v1/projects/demo-project-1/messages:send" || g.auth[0] != "Bearer at-1" {
		t.Errorf("%s, %s", g.paths[0], g.auth[0])
	}
	for i, want := range []string{
		`{"message":{"data":{"type":"application"},"notification":{"body":"Your application was accepted.","title":"Accepted"},"token":"device-1"}}`,
		`{"message":{"android":{"ttl":"5400s"},"apns":{"headers":{"apns-expiration":"1798464600"}},"data":{"type":"application"},"notification":{"body":"Your application was accepted.","title":"Accepted"},"token":"device-1"}}`,
		`{"message":{"android":{"ttl":"2419200s"},"apns":{"headers":{"apns-expiration":"1829995200"}},"data":{"type":"application"},"notification":{"body":"Your application was accepted.","title":"Accepted"},"token":"device-1"}}`,
	} {
		if got, _ := json.Marshal(g.sent[i]); string(got) != want {
			t.Errorf("sent %s\nwant %s", got, want)
		}
	}
	if g.tokens != 1 {
		t.Errorf("%d access tokens for three messages", g.tokens)
	}
}

func TestAnAccessTokenIsRenewedBeforeItEnds(t *testing.T) {
	tr, g := transport(t)
	for _, after := range []time.Duration{0, 54 * time.Minute, 2 * time.Minute} {
		g.now = g.now.Add(after)
		if err := tr.Deliver(t.Context(), to("d")); err != nil {
			t.Fatal(err)
		}
	}
	if g.tokens != 2 || g.auth[1] != "Bearer at-1" || g.auth[2] != "Bearer at-2" {
		t.Errorf("%d access tokens, used %v", g.tokens, g.auth)
	}
	// One that Google takes back is asked for again by the next try.
	g.answers = []reply{{status: 401, body: `{"error":{"code":401,"status":"UNAUTHENTICATED","message":"no"}}`}}
	if err := tr.Deliver(t.Context(), to("d")); err == nil || messages.IsPermanent(err) {
		t.Errorf("a refused access token: %v", err)
	}
	if err := tr.Deliver(t.Context(), to("d")); err != nil || g.tokens != 3 {
		t.Errorf("after it: %v, %d access tokens", err, g.tokens)
	}
}

const fcmError = `{"@type":"type.googleapis.com/google.firebase.fcm.v1.FcmError","errorCode":"`

func TestWhatEachRefusalIs(t *testing.T) {
	refusal := func(status int, word, said, details string) reply {
		b, _ := json.Marshal(said)
		return reply{status: status, body: `{"error":{"code":0,"message":` + string(b) + `,"status":"` + word + `","details":[` + details + `]}}`}
	}
	field := func(name string) string {
		return `{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"` + name + `","description":"no"}]}`
	}
	busy := refusal(429, "RESOURCE_EXHAUSTED", "slow down", fcmError+`QUOTA_EXCEEDED"}`)
	busy.header = map[string]string{"Retry-After": "7"}
	for name, tt := range map[string]struct {
		answer                   reply
		undeliverable, permanent bool
		wait                     time.Duration
	}{
		"an app that was removed":      {refusal(404, "NOT_FOUND", "Requested entity was not found.", fcmError+`UNREGISTERED"}`), true, true, 0},
		"an address of another form":   {refusal(400, "INVALID_ARGUMENT", "The registration token is not a valid FCM registration token", fcmError+`INVALID_ARGUMENT"}`), true, true, 0},
		"an address, by its field":     {refusal(400, "INVALID_ARGUMENT", "Invalid value", field("message.token")+","+fcmError+`INVALID_ARGUMENT"}`), true, true, 0},
		"an address, after many words": {refusal(400, "INVALID_ARGUMENT", strings.Repeat("Request contains an invalid argument. ", 9)+"The registration token is not valid", fcmError+`INVALID_ARGUMENT"}`), true, true, 0},
		"a refused key, and the word":  {refusal(403, "PERMISSION_DENIED", "No right to send to this registration token", fcmError+`INVALID_ARGUMENT"}`), false, false, 0},
		"a fault, and the field":       {refusal(500, "INTERNAL", "Internal error", field("message.token")), false, false, 0},
		"a reserved word in the data":  {refusal(400, "INVALID_ARGUMENT", "Invalid data payload key: from", field("message.data[0].key")+","+fcmError+`INVALID_ARGUMENT"}`), false, true, 0},
		"a message that is too big":    {refusal(400, "INVALID_ARGUMENT", "Android message is too big", fcmError+`INVALID_ARGUMENT"}`), false, true, 0},
		"a project that doesn't exist": {refusal(404, "NOT_FOUND", "Project not found", ""), false, false, 0},
		"the key of another project":   {refusal(403, "PERMISSION_DENIED", "SenderId mismatch", fcmError+`SENDER_ID_MISMATCH"}`), false, false, 0},
		"no right to send":             {refusal(403, "PERMISSION_DENIED", "The caller does not have permission", ""), false, false, 0},
		"Apple's key is missing":       {refusal(401, "UNAUTHENTICATED", "Auth error from APNS or Web Push Service", fcmError+`THIRD_PARTY_AUTH_ERROR"}`), false, false, 0},
		"too many, with a time":        {busy, false, false, 7 * time.Second},
		"too many, with none":          {refusal(429, "RESOURCE_EXHAUSTED", "slow down", fcmError+`QUOTA_EXCEEDED"}`), false, false, time.Minute},
		"away, until a time":           {reply{503, "<html>", map[string]string{"Retry-After": "Mon, 28 Dec 2026 12:02:00 GMT"}}, false, false, 2 * time.Minute},
		"broken":                       {reply{500, "", nil}, false, false, 0},
	} {
		tr, g := transport(t)
		g.answers = []reply{tt.answer}
		err := tr.Deliver(t.Context(), to("d"))
		wait, _ := messages.RetryDelay(err)
		if err == nil || messages.IsUndeliverable(err) != tt.undeliverable || messages.IsPermanent(err) != tt.permanent || wait != tt.wait {
			t.Errorf("%s: %v (undeliverable %v, permanent %v, wait %s)", name, err, messages.IsUndeliverable(err), messages.IsPermanent(err), wait)
		}
	}
}

func TestWhatNeverLeaves(t *testing.T) {
	tr, g := transport(t)
	other, none, big := to("d"), to(""), to("d")
	other.To.Channel = messages.SMS
	big.Data = map[string]string{"k": strings.Repeat("x", maxPayload-len(big.Subject)-len(big.Text))}
	if err := tr.Deliver(t.Context(), other); !messages.IsPermanent(err) || messages.IsUndeliverable(err) {
		t.Errorf("an SMS: %v", err)
	}
	if err := tr.Deliver(t.Context(), none); !messages.IsUndeliverable(err) {
		t.Errorf("no address: %v", err)
	}
	if err := tr.Deliver(t.Context(), big); !messages.IsPermanent(err) || messages.IsUndeliverable(err) {
		t.Errorf("too much: %v", err)
	}
	if len(g.sent)+g.tokens != 0 {
		t.Errorf("%d messages and %d claims left", len(g.sent), g.tokens)
	}
	big.Data["k"] = big.Data["k"][1:]
	if err := tr.Deliver(t.Context(), big); err != nil {
		t.Errorf("as much as Firebase takes: %v", err)
	}
}

func TestAKeyIsChecked(t *testing.T) {
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckKey(keyFile(t, nil)); err != nil {
		t.Errorf("a good key: %v", err)
	}
	for name, key := range map[string]cfgx.Secret{
		"nothing":             cfgx.NewSecret(""),
		"no JSON":             cfgx.NewSecret("AAAA-server-key"),
		"the app's own file":  cfgx.NewSecret(`{"project_info":{"project_id":"demo-project-1"},"client":[]}`),
		"a person's account":  keyFile(t, map[string]any{"type": "authorized_user"}),
		"no address":          keyFile(t, map[string]any{"client_email": ""}),
		"a project with a /":  keyFile(t, map[string]any{"project_id": "demo/../other"}),
		"no private key":      keyFile(t, map[string]any{"private_key": ""}),
		"half a private key":  keyFile(t, map[string]any{"private_key": "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"}),
		"a key of other math": keyFile(t, map[string]any{"private_key": inPEM(t, ec)}),
	} {
		err := CheckKey(key)
		if !stderrors.Is(err, ErrKey) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := New(config{key}); err == nil {
			t.Errorf("%s: New took it", name)
		}
	}
	if errors.KindOf(ErrKey) != errors.Invalid {
		t.Errorf("the kind of ErrKey is %v", errors.KindOf(ErrKey))
	}
	if _, err := New(nil); err == nil {
		t.Error("New took no config")
	}
}

// A key that somebody types, mends or replaces while the app runs is used by the next
// message, and until then messages wait.
func TestAKeyThatChangesWhileTheAppRuns(t *testing.T) {
	var key cfgx.Secret
	var fails error
	g := &google{t: t, now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	tr, err := New(nil, WithHTTPClient(&http.Client{Transport: g}), WithKey(func(context.Context) (cfgx.Secret, error) { return key, fails }))
	if err != nil {
		t.Fatal(err)
	}
	tr.now = func() time.Time { return g.now }
	waits := func(when string) {
		t.Helper()
		if err := tr.Deliver(t.Context(), to("d")); err == nil || messages.IsPermanent(err) || strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: %v", when, err)
		}
	}
	waits("before there is a key")
	key = cfgx.NewSecret("oops")
	waits("with a wrong one")
	key = keyFile(t, nil)
	if err := tr.Deliver(t.Context(), to("d")); err != nil {
		t.Fatal(err)
	}
	fails = stderrors.New("the database is away")
	waits("while it can't be read")
	fails = nil
	key = keyFile(t, map[string]any{"project_id": "demo-project-2"})
	if err := tr.Deliver(t.Context(), to("d")); err != nil {
		t.Fatal(err)
	}
	if g.tokens != 2 || !strings.Contains(g.paths[1], "/demo-project-2/") || g.auth[1] != "Bearer at-2" {
		t.Errorf("%d access tokens, %v, %v", g.tokens, g.paths, g.auth)
	}
	key = keyFile(t, nil)
	g.refuse = &reply{status: 400, body: `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`}
	waits("with a key that was taken back")
	if len(g.sent) != 2 {
		t.Errorf("%d messages were sent, want 2", len(g.sent))
	}
}

// Many messages at once ask for one access token.
func TestMessagesAtOnceShareAnAccessToken(t *testing.T) {
	tr, g := transport(t)
	var one sync.Mutex
	tr.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		one.Lock()
		defer one.Unlock()
		return g.RoundTrip(r)
	})}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if err := tr.Deliver(t.Context(), to("d")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if g.tokens != 1 || len(g.sent) != 20 {
		t.Errorf("%d access tokens for %d messages", g.tokens, len(g.sent))
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// eventually waits until is says yes.
func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for range 2000 {
		if is() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("not within two seconds: %s", what)
}

// A message whose time ends while another's access token is fetched leaves at once, and
// the one that asked first may leave too: the others still get the token.
func TestWhoeverWaitsForAnAccessTokenMayLeave(t *testing.T) {
	tr, g := transport(t)
	asked, answer := make(chan struct{}), make(chan struct{})
	var one sync.Mutex
	tr.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			asked <- struct{}{}
			select {
			case <-answer:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		one.Lock()
		defer one.Unlock()
		return g.RoundTrip(r)
	})}
	send := func(ctx context.Context) chan error {
		done := make(chan error, 1)
		go func() { done <- tr.Deliver(ctx, to("d")) }()
		return done
	}
	left := func(who string, done chan error) {
		t.Helper()
		select {
		case err := <-done:
			if !stderrors.Is(err, context.Canceled) || messages.IsPermanent(err) {
				t.Errorf("%s: %v", who, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s still waits", who)
		}
	}
	firstCtx, firstLeaves := context.WithCancel(t.Context())
	first := send(firstCtx)
	<-asked
	secondCtx, secondLeaves := context.WithCancel(t.Context())
	second, third := send(secondCtx), send(t.Context())
	secondLeaves()
	left("the second", second)
	firstLeaves()
	left("the first", first)
	close(answer)
	select {
	case err := <-third:
		if err != nil {
			t.Errorf("the third, whom nobody told to leave: %v", err)
		}
	case <-asked:
		t.Error("the third had to ask again")
	}
	if g.tokens != 1 || len(g.sent) != 1 {
		t.Errorf("%d access tokens and %d messages, want one of each", g.tokens, len(g.sent))
	}
}

// A client that panics is an error of the messages that wait, on whatever goroutine it runs.
func TestAClientThatPanicsWhileATokenIsFetched(t *testing.T) {
	tr, _ := transport(t)
	tr.client = &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) { panic("secret words") })}
	for range 2 { // the second isn't held up by the first
		if err := tr.Deliver(t.Context(), to("d")); err == nil || messages.IsPermanent(err) || strings.Contains(err.Error(), "secret words") {
			t.Errorf("Deliver = %v", err)
		}
	}
}

// Once a key is replaced, the old one is gone, also where the new one can't be read.
func TestAKeyThatIsReplacedIsForgotten(t *testing.T) {
	var key cfgx.Secret
	g := &google{t: t, now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	var during func()
	tr, err := New(nil, WithKey(func(context.Context) (cfgx.Secret, error) { return key, nil }), WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if during != nil && r.URL.Host == "oauth2.googleapis.com" {
			during()
		}
		return g.RoundTrip(r)
	})}))
	if err != nil {
		t.Fatal(err)
	}
	tr.now = func() time.Time { return g.now }
	holdsNothing := func(when string) {
		t.Helper()
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if tr.raw != "" || tr.of != (account{}) || tr.access != "" {
			t.Errorf("%s: the old key is still held", when)
		}
	}
	for name, broken := range map[string]cfgx.Secret{"a broken key": cfgx.NewSecret("oops"), "no key": {}} {
		key = keyFile(t, nil)
		if err := tr.Deliver(t.Context(), to("d")); err != nil {
			t.Fatal(err)
		}
		sent := len(g.sent)
		key = broken
		if err := tr.Deliver(t.Context(), to("d")); !stderrors.Is(err, ErrKey) || messages.IsPermanent(err) || len(g.sent) != sent {
			t.Errorf("%s: %v, %d messages sent with the old one", name, err, len(g.sent)-sent)
		}
		holdsNothing(name)
	}
	// Nor does a token that was being fetched for it come back afterwards.
	key = keyFile(t, nil)
	during = func() {
		if _, _, err := tr.authorizeWith(t.Context(), cfgx.NewSecret("oops")); !stderrors.Is(err, ErrKey) {
			t.Errorf("a broken key while a token is fetched: %v", err)
		}
	}
	_ = tr.Deliver(t.Context(), to("d"))
	holdsNothing("a broken key while a token is fetched")
}

// What is wrong with a key never shows any of it, in no error of any call.
func TestAnErrorNeverShowsTheKey(t *testing.T) {
	whole := keyFile(t, nil).Reveal()
	secret := strings.Split(inPEM(t, private()), "\n")[1] // a line of the private key
	if !strings.Contains(whole, "PRIVATE KEY") || !strings.Contains(whole, secret) {
		t.Fatal("the test's own key holds neither of what is looked for")
	}
	for name, key := range map[string]string{
		"cut off":              whole[:strings.Index(whole, secret)+len(secret)],
		"with a comma missing": strings.Replace(whole, `",`, `"`, 1),
		"the private key only": inPEM(t, private()),
		"of another type":      strings.Replace(whole, "service_account", "authorized_user", 1),
		"with a broken line":   strings.Replace(whole, secret, secret[:len(secret)-9]+"*", 1),
		"with a word too many": whole + secret,
		"as a number":          strings.Replace(whole, `"k1"`, "1", 1),
		"refused by Google":    whole,
	} {
		g := &google{t: t, now: time.Now(), refuse: &reply{status: 400, body: `{"error":"invalid_grant","error_description":"Invalid JWT Signature."}`}}
		tr, err := New(nil, WithHTTPClient(&http.Client{Transport: g}), WithKey(func(context.Context) (cfgx.Secret, error) { return cfgx.NewSecret(key), nil }))
		if err != nil {
			t.Fatal(err)
		}
		_, fromNew := New(config{cfgx.NewSecret(key)})
		errs := map[string]error{"Deliver": tr.Deliver(t.Context(), to("d")), "CheckKey": CheckKey(cfgx.NewSecret(key)), "New": fromNew}
		if errs["Deliver"] == nil || (errs["New"] == nil) != (key == whole) {
			t.Errorf("a key %s: %v", name, errs)
		}
		for call, err := range errs {
			if err != nil && (strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), secret[:20])) {
				t.Errorf("a key %s: the error of %s shows it: %v", name, call, err)
			}
		}
	}
}

// The key is replaced while messages go out: each goes to the project of the key whose
// access token it has, and none that begins after a replacement uses the old one.
func TestAKeyThatChangesWhileMessagesGoOut(t *testing.T) {
	const projects = 4
	keys := make([]cfgx.Secret, projects)
	for i := range keys {
		n := strconv.Itoa(i)
		keys[i] = keyFile(t, map[string]any{"project_id": "demo-project-" + n, "client_email": "push@" + n})
	}
	var (
		mu      sync.Mutex
		now     int // the key in force
		broken  bool
		refused int
	)
	give := func(r *http.Request, body string) *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
	tr, err := New(nil, WithKey(func(context.Context) (cfgx.Secret, error) {
		mu.Lock()
		defer mu.Unlock()
		if broken {
			return cfgx.NewSecret("oops"), nil
		}
		return keys[now], nil
	}), WithHTTPClient(&http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "oauth2.googleapis.com" {
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			claims, err := base64.RawURLEncoding.DecodeString(strings.Split(r.PostForm.Get("assertion"), ".")[1])
			if err != nil {
				return nil, err
			}
			var c struct{ Iss string }
			if err := json.Unmarshal(claims, &c); err != nil {
				return nil, err
			}
			return give(r, `{"access_token":"of-`+strings.TrimPrefix(c.Iss, "push@")+`","expires_in":3599}`), nil
		}
		var m struct{ Message struct{ Token string } }
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			return nil, err
		}
		of := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer of-")
		if !strings.Contains(r.URL.Path, "/demo-project-"+of+"/") {
			t.Errorf("a token of %s went to %s", of, r.URL.Path)
		}
		if of < m.Message.Token { // the key that was in force when the message began
			t.Errorf("a message that began with key %s went out with key %s", m.Message.Token, of)
		}
		return give(r, `{"name":"1"}`), nil
	})}))
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				mu.Lock()
				began := strconv.Itoa(now)
				mu.Unlock()
				if err := tr.Deliver(t.Context(), to(began)); stderrors.Is(err, ErrKey) {
					mu.Lock()
					refused++
					mu.Unlock()
				} else if err != nil {
					t.Error(err)
				}
			}
		})
	}
	for i := range projects {
		mu.Lock()
		now, broken = i, false
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		broken, refused = true, 0
		mu.Unlock()
		eventually(t, "a message meets the broken key", func() bool { mu.Lock(); defer mu.Unlock(); return refused > 0 })
	}
	close(stop)
	wg.Wait()
}
