// Package webpush implements a Web Push transport (RFC 8030) with RFC 8291
// (aes128gcm) payload encryption and RFC 8292 (VAPID) ES256 authentication.
package webpush // import "github.com/epistemer/messages/webpush"

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/messages"
)

const (
	// maxEncryptedPayloadSize is the 4096-octet encrypted payload body limit (RFC 8030 §7.2, RFC 8291 §4).
	maxEncryptedPayloadSize = 4096
	// recordSize is the single-record size in the aes128gcm header (RFC 8188 §2.1, RFC 8291 §4 & §5).
	recordSize = 4096
	// headerSize is 16 (salt) + 4 (rs) + 1 (idlen=65) + 65 (uncompressed P-256 point) = 86 octets.
	headerSize = 86
	// defaultTTLSeconds is the default 24h TTL when Envelope.NotAfter is zero.
	defaultTTLSeconds = 86400
	// vapidTokenDuration is the validity window for a VAPID JWT (<= 24h per RFC 8292 §2).
	vapidTokenDuration = 12 * time.Hour
)

// Config is the getter interface for Web Push VAPID delivery (ADR 0005).
type Config interface {
	MessagesWebPushVAPIDPublicKey() string
	MessagesWebPushVAPIDPrivateKey() cfgx.Secret
	MessagesWebPushSubscriber() string // mailto: or https: contact URI for VAPID sub claim.
}

// Subscription is the client's W3C Push API subscription JSON marshaled into Recipient.Address.
type Subscription struct {
	Endpoint string           `json:"endpoint"`
	Keys     SubscriptionKeys `json:"keys"`
}

// SubscriptionKeys holds the client's P-256 ECDH public key (p256dh) and 16-byte authentication secret (auth), base64url-encoded.
type SubscriptionKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

// Option configures a Web Push Transport.
type Option func(*options)

type options struct {
	client       *http.Client
	rand         io.Reader
	ephemeralKey func() (*ecdh.PrivateKey, error)
	now          func() time.Time
}

// WithHTTPClient overrides the *http.Client used to POST encrypted payloads to push endpoints.
func WithHTTPClient(c *http.Client) Option {
	return func(o *options) {
		if c != nil {
			o.client = c
		}
	}
}

// Transport delivers Push envelopes over Web Push (RFC 8030) with RFC 8291 (aes128gcm) payload encryption and RFC 8292 (VAPID) ES256 authentication.
type Transport struct {
	vapidPriv    *ecdsa.PrivateKey
	vapidPubB64  string
	subscriber   string
	client       *http.Client
	rand         io.Reader
	ephemeralKey func() (*ecdh.PrivateKey, error)
	now          func() time.Time
}

// New parses and validates the VAPID key pair and subscriber URI in cfg and returns a Web Push Transport.
func New(cfg Config, opts ...Option) (*Transport, error) {
	if cfg == nil {
		return nil, errors.New("webpush: nil config")
	}

	if err := checkConfigured(cfg); err != nil {
		return nil, err
	}
	rawPub, err := decodeBase64URL(strings.TrimSpace(cfg.MessagesWebPushVAPIDPublicKey()))
	if err != nil {
		return nil, fmt.Errorf("webpush: invalid VAPID public key encoding: %w", err)
	}
	pubKey, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), rawPub)
	if err != nil {
		return nil, fmt.Errorf("webpush: invalid VAPID public key: %w", err)
	}

	rawPriv, err := decodeBase64URL(strings.TrimSpace(cfg.MessagesWebPushVAPIDPrivateKey().Reveal()))
	if err != nil {
		return nil, errors.New("webpush: invalid VAPID private key encoding")
	}
	privKey, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), rawPriv)
	if err != nil {
		return nil, errors.New("webpush: invalid VAPID private key")
	}
	if !privKey.PublicKey.Equal(pubKey) {
		return nil, errors.New("webpush: VAPID public key does not match private key")
	}

	sub := strings.TrimSpace(cfg.MessagesWebPushSubscriber())
	if err := validateSubscriber(sub); err != nil {
		return nil, err
	}

	o := options{
		client: http.DefaultClient,
		rand:   rand.Reader,
		now:    time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}

	if o.ephemeralKey == nil {
		rng := o.rand
		o.ephemeralKey = func() (*ecdh.PrivateKey, error) {
			return ecdh.P256().GenerateKey(rng)
		}
	}

	pubBytes, err := pubKey.Bytes()
	if err != nil {
		return nil, errors.New("webpush: failed to encode VAPID public key")
	}

	return &Transport{
		vapidPriv:    privKey,
		vapidPubB64:  base64.RawURLEncoding.EncodeToString(pubBytes),
		subscriber:   sub,
		client:       o.client,
		rand:         o.rand,
		ephemeralKey: o.ephemeralKey,
		now:          o.now,
	}, nil
}

func validateSubscriber(sub string) error {
	if sub == "" {
		return errors.New("webpush: empty subscriber URI")
	}
	u, err := url.Parse(sub)
	if err != nil {
		return errors.New("webpush: invalid subscriber URI")
	}
	switch strings.ToLower(u.Scheme) {
	case "mailto":
		if u.Opaque == "" && u.Path == "" {
			return errors.New("webpush: mailto subscriber URI requires an address")
		}
	case "https":
		if u.Host == "" {
			return errors.New("webpush: https subscriber URI requires a host")
		}
	default:
		return errors.New("webpush: subscriber URI must use mailto: or https: scheme")
	}
	return nil
}

type pushPayload struct {
	Title string            `json:"title"`
	Body  string            `json:"body"`
	Data  map[string]string `json:"data"`
}

// Deliver parses e.To.Address as a JSON Subscription, encrypts the JSON payload {"title": e.Subject, "body": e.Text, "data": e.Data}
// (refusing payloads over 4096 bytes as messages.Permanent), signs the VAPID Authorization header, and POSTs to Endpoint,
// mapping 404/410 to messages.Undeliverable, 429/503 (with Retry-After) to messages.RetryAfter, other 4xx to messages.Permanent, and 5xx/network errors to temporary errors.
func (t *Transport) Deliver(ctx context.Context, e messages.Envelope) error {
	sub, uaPub, authSecret, aud, err := parseSubscription(e.To.Address)
	if err != nil {
		return messages.Undeliverable(err)
	}

	plaintext, err := json.Marshal(pushPayload{
		Title: e.Subject,
		Body:  e.Text,
		Data:  e.Data,
	})
	if err != nil {
		return messages.Permanent(errors.New("webpush: failed to marshal payload"))
	}

	body, err := encryptRFC8291(t.rand, t.ephemeralKey, uaPub, authSecret, plaintext)
	if err != nil {
		return err
	}
	if len(body) > maxEncryptedPayloadSize {
		return messages.Permanent(errors.New("webpush: encrypted payload exceeds 4096 bytes"))
	}

	now := t.now()
	ttl := computeTTL(now, e.NotAfter)

	jwtToken, err := t.signVAPIDJWT(aud, now.Add(vapidTokenDuration))
	if err != nil {
		return messages.Permanent(errors.New("webpush: failed to sign VAPID token"))
	}
	authHeader := "vapid t=" + jwtToken + ", k=" + t.vapidPubB64

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return messages.Permanent(errors.New("webpush: invalid request endpoint"))
	}
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(ttl))
	req.Header.Set("Authorization", authHeader)

	resp, err := t.client.Do(req)
	if err != nil {
		return errors.New("webpush: request failed")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	return classifyResponse(resp, now)
}

func parseSubscription(addr string) (Subscription, *ecdh.PublicKey, []byte, string, error) {
	var sub Subscription
	if err := json.Unmarshal([]byte(addr), &sub); err != nil {
		return Subscription{}, nil, nil, "", errors.New("webpush: invalid subscription JSON")
	}
	if sub.Endpoint == "" {
		return Subscription{}, nil, nil, "", errors.New("webpush: missing subscription endpoint")
	}
	u, err := url.Parse(sub.Endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return Subscription{}, nil, nil, "", errors.New("webpush: invalid subscription endpoint URL")
	}
	aud := u.Scheme + "://" + u.Host

	rawP256, err := decodeBase64URL(sub.Keys.P256DH)
	if err != nil {
		return Subscription{}, nil, nil, "", errors.New("webpush: invalid p256dh key encoding")
	}
	uaPub, err := ecdh.P256().NewPublicKey(rawP256)
	if err != nil {
		return Subscription{}, nil, nil, "", errors.New("webpush: invalid p256dh public key")
	}

	authSecret, err := decodeBase64URL(sub.Keys.Auth)
	if err != nil || len(authSecret) != 16 {
		return Subscription{}, nil, nil, "", errors.New("webpush: invalid auth secret (must be 16 bytes)")
	}

	return sub, uaPub, authSecret, aud, nil
}

func computeTTL(now, notAfter time.Time) int {
	if notAfter.IsZero() {
		return defaultTTLSeconds
	}
	d := notAfter.Sub(now)
	if d <= 0 {
		return 0
	}
	sec := int(d / time.Second)
	if d%time.Second != 0 {
		sec++
	}
	return sec
}

// encryptRFC8291 encrypts plaintext for uaPub and authSecret per RFC 8291 and RFC 8188 (aes128gcm).
func encryptRFC8291(rng io.Reader, genKey func() (*ecdh.PrivateKey, error), uaPub *ecdh.PublicKey, authSecret, plaintext []byte) ([]byte, error) {
	// RFC 8291 §4: max 4096 octets total body = 86 header + plaintext + 1 delimiter + 16 GCM tag.
	if headerSize+len(plaintext)+1+16 > maxEncryptedPayloadSize {
		return nil, messages.Permanent(errors.New("webpush: encrypted payload exceeds 4096 bytes"))
	}

	asPriv, err := genKey()
	if err != nil {
		return nil, errors.New("webpush: failed to generate ephemeral key")
	}

	var salt [16]byte
	if _, err := io.ReadFull(rng, salt[:]); err != nil {
		return nil, errors.New("webpush: failed to read random salt")
	}

	return encryptWithKeyAndSalt(asPriv, uaPub, authSecret, salt[:], plaintext)
}

func encryptWithKeyAndSalt(asPriv *ecdh.PrivateKey, uaPub *ecdh.PublicKey, authSecret, salt, plaintext []byte) ([]byte, error) {
	if headerSize+len(plaintext)+1+16 > maxEncryptedPayloadSize {
		return nil, messages.Permanent(errors.New("webpush: encrypted payload exceeds 4096 bytes"))
	}

	sharedSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, messages.Undeliverable(errors.New("webpush: ECDH key agreement failed"))
	}

	asPubBytes := asPriv.PublicKey().Bytes()
	uaPubBytes := uaPub.Bytes()

	cek, nonce, err := deriveCEKAndNonce(sharedSecret, authSecret, salt, uaPubBytes, asPubBytes)
	if err != nil {
		return nil, errors.New("webpush: key derivation failed")
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, errors.New("webpush: failed to create AES cipher")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("webpush: failed to create AES-GCM")
	}

	// RFC 8188 §2 & RFC 8291 §4: single record with padding delimiter 0x02 and zero padding octets.
	padded := make([]byte, len(plaintext)+1)
	copy(padded, plaintext)
	padded[len(plaintext)] = 0x02

	// Header: salt (16) || rs (4, uint32 big-endian = 4096) || idlen (1 = 65) || keyid (65, as_public).
	out := make([]byte, headerSize, headerSize+len(padded)+aead.Overhead())
	copy(out[0:16], salt)
	binary.BigEndian.PutUint32(out[16:20], recordSize)
	out[20] = byte(len(asPubBytes))
	copy(out[21:86], asPubBytes)

	out = aead.Seal(out, nonce, padded, nil)
	return out, nil
}

func deriveCEKAndNonce(sharedSecret, authSecret, salt, uaPubBytes, asPubBytes []byte) (cek, nonce []byte, err error) {
	// RFC 8291 §3.3: key_info = "WebPush: info" || 0x00 || ua_public || as_public
	var keyInfo strings.Builder
	keyInfo.Grow(14 + len(uaPubBytes) + len(asPubBytes))
	keyInfo.WriteString("WebPush: info\x00")
	keyInfo.Write(uaPubBytes)
	keyInfo.Write(asPubBytes)

	ikm, err := hkdf.Key(sha256.New, sharedSecret, authSecret, keyInfo.String(), 32)
	if err != nil {
		return nil, nil, err
	}

	// RFC 8188 §2.2 & §2.3 / RFC 8291 §3.4:
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, nil, err
	}
	cek, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, nil, err
	}
	nonce, err = hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, nil, err
	}
	return cek, nonce, nil
}

const jwtHeaderB64 = "eyJ0eXAiOiJKV1QiLCJhbGciOiJFUzI1NiJ9" // base64url(`{"typ":"JWT","alg":"ES256"}`)

type vapidClaims struct {
	Aud string `json:"aud"`
	Exp int64  `json:"exp"`
	Sub string `json:"sub"`
}

func (t *Transport) signVAPIDJWT(aud string, exp time.Time) (string, error) {
	claimsJSON, err := json.Marshal(vapidClaims{
		Aud: aud,
		Exp: exp.Unix(),
		Sub: t.subscriber,
	})
	if err != nil {
		return "", err
	}
	claimsB64 := base64.RawURLEncoding.EncodeToString(claimsJSON)
	signingInput := jwtHeaderB64 + "." + claimsB64

	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(t.rand, t.vapidPriv, digest[:])
	if err != nil {
		return "", err
	}

	var sig [64]byte
	r.FillBytes(sig[0:32])
	s.FillBytes(sig[32:64])
	sigB64 := base64.RawURLEncoding.EncodeToString(sig[:])

	return signingInput + "." + sigB64, nil
}

func classifyResponse(resp *http.Response, now time.Time) error {
	code := resp.StatusCode
	switch {
	case code == http.StatusCreated || (code >= 200 && code < 300):
		return nil
	case code == http.StatusNotFound || code == http.StatusGone:
		return messages.Undeliverable(fmt.Errorf("webpush: subscription gone (HTTP %d)", code))
	case code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable:
		err := fmt.Errorf("webpush: service throttled or unavailable (HTTP %d)", code)
		if d, ok := parseRetryAfter(resp.Header.Get("Retry-After"), now); ok {
			return messages.RetryAfter(d, err)
		}
		return messages.RetryAfter(0, err)
	case code >= 400 && code < 500:
		return messages.Permanent(fmt.Errorf("webpush: request rejected (HTTP %d)", code))
	default:
		return fmt.Errorf("webpush: unexpected server response (HTTP %d)", code)
	}
}

func parseRetryAfter(val string, now time.Time) (time.Duration, bool) {
	val = strings.TrimSpace(val)
	if val == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(val, 10, 64); err == nil {
		if secs < 0 {
			return 0, true
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(val); err == nil {
		d := t.Sub(now)
		if d < 0 {
			return 0, true
		}
		return d, true
	}
	return 0, false
}

func decodeBase64URL(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	return base64.RawURLEncoding.DecodeString(s)
}

// checkConfigured refuses a missing key by name (A6, Confab F77): the schema
// no longer marks the keys required, so an app that doesn't send push can
// leave them out, and one that does fails here, at start.
func checkConfigured(cfg Config) error {
	var missing []string
	if strings.TrimSpace(cfg.MessagesWebPushVAPIDPublicKey()) == "" {
		missing = append(missing, "messages.webpush.vapid_public_key")
	}
	if strings.TrimSpace(cfg.MessagesWebPushVAPIDPrivateKey().Reveal()) == "" {
		missing = append(missing, "messages.webpush.vapid_private_key")
	}
	if strings.TrimSpace(cfg.MessagesWebPushSubscriber()) == "" {
		missing = append(missing, "messages.webpush.subscriber")
	}
	if len(missing) > 0 {
		return fmt.Errorf("webpush: not configured, set %s", strings.Join(missing, ", "))
	}
	return nil
}
