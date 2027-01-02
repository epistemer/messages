// Package fcm implements a push transport over Firebase Cloud Messaging's HTTP v1 API,
// with the standard library alone (ADR 0009).
package fcm // import "github.com/epistemer/messages/fcm"

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/errors"
	"github.com/epistemer/messages"
)

const (
	// tokenURL gives access tokens. The key file names one too, which isn't read: a key
	// that somebody else wrote would have the app call any address.
	tokenURL = "https://oauth2.googleapis.com/token"
	sendURL  = "https://fcm.googleapis.com/v1/projects/%s/messages:send"
	scope    = "https://www.googleapis.com/auth/firebase.messaging"

	maxPayload = 4096                // title, body and data together, as FCM counts them
	maxTTL     = 28 * 24 * time.Hour // the longest that FCM keeps a message, and its default
	assertion  = time.Hour           // the longest that Google takes one for
	early      = 5 * time.Minute     // an access token is renewed this long before it ends
	asking     = 10 * time.Second    // the most that asking for an access token may take
	quotaWait  = time.Minute         // what FCM asks for where a refusal names no time
	maxAnswer  = 64 << 10
	maxRefused = 200 // of a refusal's text in an error
)

// ErrKey is a key that isn't the key file of a Firebase service account. It is public, for
// the page where somebody types one.
var ErrKey = errors.Key("errors.messages.fcm.key", "this isn't the key file of a Firebase service account", errors.Invalid)

// Config is the getter interface for delivery through Firebase.
type Config interface {
	MessagesFCMKey() cfgx.Secret // the key file (JSON) of a Firebase service account, whole
}

// Option configures a Transport.
type Option func(*Transport)

// WithHTTPClient overrides the *http.Client that calls Google.
func WithHTTPClient(c *http.Client) Option {
	return func(t *Transport) {
		if c != nil {
			t.client = c
		}
	}
}

// WithKey reads the key from somewhere else than cfg, which may be nil then: a store where
// people change it while the app runs. It is called for each message. While it gives an
// error, or a key that is empty or wrong, messages wait and are tried again: none that
// begins after a key was replaced uses the old one, also where the new one is no key (ErrKey).
func WithKey(key func(ctx context.Context) (cfgx.Secret, error)) Option {
	return func(t *Transport) { t.key = key }
}

// Transport delivers Push envelopes through Firebase Cloud Messaging to Android and iOS
// apps. Recipient.Address is the registration token that Firebase gave the app.
type Transport struct {
	client *http.Client
	key    func(context.Context) (cfgx.Secret, error)
	now    func() time.Time

	mu     sync.Mutex // never held while Google is asked
	raw    string     // the key that what follows is of, or "": none
	of     account
	access string
	until  time.Time
	asked  *exchanging // for an access token now, or nil
}

// exchanging is one request for an access token, which every message that needs one waits
// for. What it gave may be read once done is closed.
type exchanging struct {
	done   chan struct{}
	access string
	err    error
}

// New returns a Transport with the key in cfg, which it checks, or with that of WithKey.
func New(cfg Config, opts ...Option) (*Transport, error) {
	t := &Transport{client: http.DefaultClient, now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	if t.key != nil {
		return t, nil
	}
	if cfg == nil {
		return nil, stderrors.New("fcm: nil config")
	}
	key := cfg.MessagesFCMKey()
	if strings.TrimSpace(key.Reveal()) == "" {
		return nil, stderrors.New("fcm: messages.fcm.key is not set")
	}
	if err := CheckKey(key); err != nil {
		return nil, fmt.Errorf("fcm: messages.fcm.key: %w", err)
	}
	t.key = func(context.Context) (cfgx.Secret, error) { return key, nil }
	return t, nil
}

// CheckKey says whether key is the key file of a service account (ErrKey). It asks Google
// nothing, so a key that was taken back passes.
func CheckKey(key cfgx.Secret) error {
	_, err := parse(key.Reveal())
	return err
}

// account is what is read of a key file.
type account struct {
	project, email, id string
	private            *rsa.PrivateKey
}

// projectID is the form of a project's ID, which goes into an address.
var projectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func parse(key string) (account, error) {
	var file struct {
		Type    string `json:"type"`
		Project string `json:"project_id"`
		KeyID   string `json:"private_key_id"`
		Private string `json:"private_key"`
		Email   string `json:"client_email"`
	}
	// What is wrong with it isn't said: a decoder's error may quote the key.
	if json.Unmarshal([]byte(key), &file) != nil || file.Type != "service_account" || file.Email == "" || !projectID.MatchString(file.Project) {
		return account{}, ErrKey
	}
	block, _ := pem.Decode([]byte(file.Private))
	if block == nil {
		return account{}, ErrKey
	}
	private, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return account{}, ErrKey
	}
	signer, ok := private.(*rsa.PrivateKey)
	if !ok {
		return account{}, ErrKey
	}
	return account{project: file.Project, email: file.Email, id: file.KeyID, private: signer}, nil
}

type notification struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
}

type android struct {
	TTL string `json:"ttl"`
}

type apns struct {
	Headers map[string]string `json:"headers"`
}

type push struct {
	Token        string            `json:"token"`
	Notification notification      `json:"notification"`
	Data         map[string]string `json:"data,omitempty"`
	Android      *android          `json:"android,omitempty"`
	APNS         *apns             `json:"apns,omitempty"`
}

// Deliver sends e to one device: Subject as the title, Text as the body and Data beside
// them, kept by Google until NotAfter for a phone that is off.
//
// An address that Firebase no longer knows, or never gave, is messages.Undeliverable. Too
// many messages, or a Firebase that is away, is messages.RetryAfter, and a message that
// Firebase refuses is messages.Permanent. A refused key is neither: the message waits
// until somebody mends the key, and is given up as any other that can't be sent.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error {
	if e.To.Channel != messages.Push {
		return messages.Permanent(fmt.Errorf("fcm: channel %s", e.To.Channel))
	}
	if e.To.Address == "" {
		return messages.Undeliverable(stderrors.New("fcm: no registration token"))
	}
	size := len(e.Subject) + len(e.Text)
	for k, v := range e.Data {
		size += len(k) + len(v)
	}
	if size > maxPayload {
		return messages.Permanent(fmt.Errorf("fcm: %d bytes of title, body and data, and Firebase takes %d", size, maxPayload))
	}
	m := push{Token: e.To.Address, Notification: notification{Title: e.Subject, Body: e.Text}, Data: e.Data}
	if !e.NotAfter.IsZero() {
		left := min(max(e.NotAfter.Sub(t.now()), 0), maxTTL).Truncate(time.Second)
		m.Android = &android{TTL: strconv.FormatInt(int64(left/time.Second), 10) + "s"}
		m.APNS = &apns{Headers: map[string]string{"apns-expiration": strconv.FormatInt(e.NotAfter.Unix(), 10)}}
	}
	body, err := json.Marshal(struct {
		Message push `json:"message"`
	}{m})
	if err != nil {
		return messages.Permanent(err)
	}
	project, access, err := t.authorize(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf(sendURL, project), bytes.NewReader(body))
	if err != nil {
		return messages.Permanent(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+access)
	res, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("fcm: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxAnswer))
		return nil
	}
	return t.refusal(res, access)
}

// The codes of FcmError that say more than the answer's status.
const (
	codeUnregistered = "UNREGISTERED"
	codeInvalid      = "INVALID_ARGUMENT"
	codeThirdParty   = "THIRD_PARTY_AUTH_ERROR"
)

// answer is Google's form of a refusal.
type answer struct {
	Error struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Details []struct {
			Code   string `json:"errorCode"` // of an FcmError
			Fields []struct {
				Field string `json:"field"`
			} `json:"fieldViolations"` // of a BadRequest
		} `json:"details"`
	} `json:"error"`
}

func (t *Transport) refusal(res *http.Response, access string) error {
	var a answer
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	_ = json.Unmarshal(raw, &a) // what isn't JSON has its status alone
	var code string
	var fields []string
	for _, d := range a.Error.Details {
		if d.Code != "" {
			code = d.Code
		}
		for _, f := range d.Fields {
			fields = append(fields, f.Field)
		}
	}
	// Firebase says that the address is wrong with a 400 alone, and the code alone doesn't
	// say that it is the address: a message that is too big has it too.
	address := res.StatusCode == http.StatusBadRequest &&
		(len(fields) == 1 && fields[0] == "message.token" ||
			code == codeInvalid && len(fields) == 0 && strings.Contains(strings.ToLower(a.Error.Message), "registration token"))
	said := a.Error.Message // the error holds its start
	if len(said) > maxRefused {
		said = strings.ToValidUTF8(said[:maxRefused], "")
	}
	err := fmt.Errorf("fcm: HTTP %d %s %s: %s", res.StatusCode, a.Error.Status, code, said)
	switch {
	case code == codeUnregistered, address:
		return messages.Undeliverable(err)
	case res.StatusCode == http.StatusTooManyRequests, res.StatusCode == http.StatusServiceUnavailable:
		wait := quotaWait
		if d, ok := retryAfter(res.Header.Get("Retry-After"), t.now()); ok {
			wait = d
		}
		return messages.RetryAfter(wait, err)
	case res.StatusCode == http.StatusBadRequest:
		return messages.Permanent(err)
	case res.StatusCode == http.StatusUnauthorized && code != codeThirdParty:
		t.forget(access)
	}
	// 401, 403 and 404 beside those above are the key's or the project's fault, which
	// somebody can mend, and never the address's.
	return err
}

// authorize gives the key's project and an access token for it, which one key's messages
// share until shortly before it ends.
func (t *Transport) authorize(ctx context.Context) (project, access string, err error) {
	key, err := t.key(ctx)
	if err != nil {
		return "", "", fmt.Errorf("fcm: the key can't be read: %w", err)
	}
	return t.authorizeWith(ctx, key)
}

func (t *Transport) authorizeWith(ctx context.Context, key cfgx.Secret) (project, access string, err error) {
	project, access, asked, err := t.held(ctx, key)
	if err != nil || asked == nil {
		return project, access, err
	}
	select {
	case <-asked.done:
		return project, asked.access, asked.err
	case <-ctx.Done():
		return "", "", fmt.Errorf("fcm: waiting for an access token: %w", ctx.Err())
	}
}

// held gives the access token that is held for key, or the request for one to wait for, which it
// starts where none is under way.
func (t *Transport) held(ctx context.Context, key cfgx.Secret) (project, access string, asked *exchanging, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if raw := key.Reveal(); raw == "" || raw != t.raw {
		// The key was replaced: nothing of the old one stays, whatever the new one is.
		t.raw, t.of, t.access, t.until, t.asked = "", account{}, "", time.Time{}, nil
		of, err := parse(raw)
		if err != nil {
			return "", "", nil, fmt.Errorf("fcm: %w", err)
		}
		t.raw, t.of = raw, of
	}
	if t.access != "" && t.now().Before(t.until) {
		return t.of.project, t.access, nil, nil
	}
	if t.asked == nil {
		t.access, t.asked = "", &exchanging{done: make(chan struct{})}
		go t.ask(context.WithoutCancel(ctx), t.asked, t.of)
	}
	return t.of.project, "", t.asked, nil
}

// ask asks Google for an access token on behalf of every message that waits for one, so it
// doesn't end with the context of the first. It is kept unless the key was replaced meanwhile.
func (t *Transport) ask(ctx context.Context, asked *exchanging, of account) {
	ctx, cancel := context.WithTimeout(ctx, asking)
	defer cancel()
	access, lasts, err := t.exchange(ctx, of)
	asked.access, asked.err = access, err
	t.mu.Lock()
	if t.asked == asked {
		t.asked = nil
		if err == nil {
			t.access, t.until = access, t.now().Add(lasts-min(early, lasts/2))
		}
	}
	t.mu.Unlock()
	close(asked.done)
}

// forget has the next message ask for a new access token, unless one was fetched since.
func (t *Transport) forget(access string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.access == access {
		t.access = ""
	}
}

// exchange gives a signed claim for an access token (RFC 7523).
func (t *Transport) exchange(ctx context.Context, of account) (access string, lasts time.Duration, err error) {
	defer func() {
		// It runs on a goroutine of its own, where a client that panics would end the program.
		// What it said may hold anything, so its type alone is told.
		if fault := recover(); fault != nil {
			access, lasts, err = "", 0, fmt.Errorf("fcm: asking for an access token panicked (%T)", fault)
		}
	}()
	now := t.now()
	signed, err := sign(of, now)
	if err != nil {
		return "", 0, err
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {signed}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := t.client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("fcm: %w", err)
	}
	defer res.Body.Close()
	var a struct {
		Access  string `json:"access_token"`
		Seconds int64  `json:"expires_in"`
		Error   string `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return "", 0, fmt.Errorf("fcm: %w", err)
	}
	if json.Unmarshal(raw, &a) != nil || res.StatusCode != http.StatusOK || a.Access == "" {
		return "", 0, fmt.Errorf("fcm: Google gave no access for the key: HTTP %d %.*s", res.StatusCode, maxRefused, a.Error)
	}
	return a.Access, time.Duration(a.Seconds) * time.Second, nil
}

func sign(of account, now time.Time) (string, error) {
	part := func(v any) (string, error) {
		b, err := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b), err
	}
	head, err := part(map[string]string{"alg": "RS256", "typ": "JWT", "kid": of.id})
	if err != nil {
		return "", err
	}
	claims, err := part(map[string]any{"iss": of.email, "scope": scope, "aud": tokenURL, "iat": now.Unix(), "exp": now.Add(assertion).Unix()})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(head + "." + claims))
	signature, err := rsa.SignPKCS1v15(rand.Reader, of.private, crypto.SHA256, sum[:])
	if err != nil {
		return "", stderrors.New("fcm: the key can't sign")
	}
	return head + "." + claims + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func retryAfter(header string, now time.Time) (time.Duration, bool) {
	if s, err := strconv.ParseInt(strings.TrimSpace(header), 10, 32); err == nil {
		return time.Duration(max(s, 0)) * time.Second, true
	}
	if at, err := http.ParseTime(header); err == nil {
		return max(at.Sub(now), 0), true
	}
	return 0, false
}
