package webpush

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
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/epistemer/cfgx"
	"github.com/epistemer/messages"
)

type testConfig struct {
	pub  string
	priv cfgx.Secret
	sub  string
}

func (c testConfig) MessagesWebPushVAPIDPublicKey() string       { return c.pub }
func (c testConfig) MessagesWebPushVAPIDPrivateKey() cfgx.Secret { return c.priv }
func (c testConfig) MessagesWebPushSubscriber() string           { return c.sub }

func mustDecodeB64(t *testing.T, s string) []byte {
	t.Helper()
	cleaned := strings.Join(strings.Fields(s), "")
	b, err := decodeBase64URL(cleaned)
	if err != nil {
		t.Fatalf("decodeBase64URL(%q): %v", s, err)
	}
	return b
}

// decryptRFC8291 decrypts an aes128gcm Web Push body using the user agent's private key and auth secret.
func decryptRFC8291(t *testing.T, uaPriv *ecdh.PrivateKey, authSecret, body []byte) []byte {
	t.Helper()
	if len(body) < headerSize+1+16 {
		t.Fatalf("encrypted body too short: %d", len(body))
	}
	salt := body[0:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	if rs < 18 {
		t.Fatalf("invalid record size rs=%d", rs)
	}
	idLen := int(body[20])
	if idLen != 65 {
		t.Fatalf("unexpected idlen=%d, want 65", idLen)
	}
	asPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("NewPublicKey(asPub): %v", err)
	}
	sharedSecret, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatalf("uaPriv.ECDH(asPub): %v", err)
	}

	cek, nonce, err := deriveCEKAndNonce(sharedSecret, authSecret, salt, uaPriv.PublicKey().Bytes(), asPubBytes)
	if err != nil {
		t.Fatalf("deriveCEKAndNonce: %v", err)
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM: %v", err)
	}

	padded, err := aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("aead.Open: %v", err)
	}

	// RFC 8188 §2 & RFC 8291 §4: strip trailing 0x00 padding and check 0x02 delimiter.
	i := len(padded) - 1
	for i >= 0 && padded[i] == 0x00 {
		i--
	}
	if i < 0 || padded[i] != 0x02 {
		t.Fatalf("invalid padding delimiter at index %d in %x", i, padded)
	}
	return padded[:i]
}

func TestRFC8291Section5AndAppendixAVector(t *testing.T) {
	// Inputs from RFC 8291 Section 5 and Appendix A.
	const (
		plaintextStr  = "When I grow up, I want to be a watermelon"
		plaintextB64  = "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24"
		authSecretB64 = "BTBZMqHH6r4Tts7J_aSIgg"
		uaPrivB64     = "q1dXpw3UpT5VOmu_cf_v6ih07Aems3njxI-JWgLcM94"
		uaPubB64      = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
		asPrivB64     = "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"
		asPubB64      = "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
		saltB64       = "DGv6ra1nlYgDCS1FRnbzlw"

		// Expected intermediate values from Appendix A.
		wantECDHSecretB64 = "kyrL1jIIOHEzg3sM2ZWRHDRB62YACZhhSlknJ672kSs"
		wantPRKKeyB64     = "Snr3JMxaHVDXHWJn5wdC52WjpCtd2EIEGBykDcZW32k"
		wantKeyInfoB64    = "V2ViUHVzaDogaW5mbwAEJXGyvs3942BVGq8e0PTNNmwRzr5VX4m8t7GGpTM5FzFo7OLr4BhZe9MEebhuPI-OztV3ylkYfpJGmQ22ggCLDgT-M_SrDepxkU21WCP3O1SUj0EwbZIHMtu5pZpTKGSCIA5Zent7wmC6HCJ5mFgJkuk5cwAvMBKiiujwa7t45ewP"
		wantIKMB64        = "S4lYMb_L0FxCeq0WhDx813KgSYqU26kOyzWUdsXYyrg"
		wantPRKB64        = "09_eUZGrsvxChDCGRCdkLiDXrReGOEVeSCdCcPBSJSc"
		wantCEKInfoB64    = "Q29udGVudC1FbmNvZGluZzogYWVzMTI4Z2NtAA"
		wantCEKB64        = "oIhVW04MRdy2XN9CiKLxTg"
		wantNonceInfoB64  = "Q29udGVudC1FbmNvZGluZzogbm9uY2UA"
		wantNonceB64      = "4h_95klXJ5E_qnoN"
		wantHeaderB64     = "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8"
		wantCiphertextB64 = "8pfeW0KbunFT06SuDKoJH9Ql87S1QUrdirN6GcG7sFz1y1sqLgVi1VhjVkHsUoEsbI_0LpXMuGvnzQ"

		// Expected full HTTP body from Section 5.
		wantBodyB64 = `
			DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml
			mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT
			pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN`
	)

	plaintext := mustDecodeB64(t, plaintextB64)
	if string(plaintext) != plaintextStr {
		t.Fatalf("plaintext = %q, want %q", plaintext, plaintextStr)
	}
	authSecret := mustDecodeB64(t, authSecretB64)
	uaPrivBytes := mustDecodeB64(t, uaPrivB64)
	uaPubBytes := mustDecodeB64(t, uaPubB64)
	asPrivBytes := mustDecodeB64(t, asPrivB64)
	asPubBytes := mustDecodeB64(t, asPubB64)
	salt := mustDecodeB64(t, saltB64)

	uaPriv, err := ecdh.P256().NewPrivateKey(uaPrivBytes)
	if err != nil {
		t.Fatalf("NewPrivateKey(uaPriv): %v", err)
	}
	if !bytes.Equal(uaPriv.PublicKey().Bytes(), uaPubBytes) {
		t.Fatalf("uaPriv public key mismatch")
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		t.Fatalf("NewPublicKey(uaPub): %v", err)
	}

	asPriv, err := ecdh.P256().NewPrivateKey(asPrivBytes)
	if err != nil {
		t.Fatalf("NewPrivateKey(asPriv): %v", err)
	}
	if !bytes.Equal(asPriv.PublicKey().Bytes(), asPubBytes) {
		t.Fatalf("asPriv public key mismatch")
	}

	// Verify intermediate values match Appendix A byte-for-byte.
	ecdhSecret, err := asPriv.ECDH(uaPub)
	if err != nil {
		t.Fatalf("asPriv.ECDH(uaPub): %v", err)
	}
	if !bytes.Equal(ecdhSecret, mustDecodeB64(t, wantECDHSecretB64)) {
		t.Fatalf("ecdh_secret = %x, want %x", ecdhSecret, mustDecodeB64(t, wantECDHSecretB64))
	}

	prkKey, err := hkdf.Extract(sha256.New, ecdhSecret, authSecret)
	if err != nil {
		t.Fatalf("hkdf.Extract(prkKey): %v", err)
	}
	if !bytes.Equal(prkKey, mustDecodeB64(t, wantPRKKeyB64)) {
		t.Fatalf("PRK_key = %x, want %x", prkKey, mustDecodeB64(t, wantPRKKeyB64))
	}

	keyInfo := append([]byte("WebPush: info\x00"), uaPubBytes...)
	keyInfo = append(keyInfo, asPubBytes...)
	if !bytes.Equal(keyInfo, mustDecodeB64(t, wantKeyInfoB64)) {
		t.Fatalf("key_info mismatch")
	}

	ikm, err := hkdf.Expand(sha256.New, prkKey, string(keyInfo), 32)
	if err != nil {
		t.Fatalf("hkdf.Expand(ikm): %v", err)
	}
	if !bytes.Equal(ikm, mustDecodeB64(t, wantIKMB64)) {
		t.Fatalf("IKM = %x, want %x", ikm, mustDecodeB64(t, wantIKMB64))
	}

	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		t.Fatalf("hkdf.Extract(prk): %v", err)
	}
	if !bytes.Equal(prk, mustDecodeB64(t, wantPRKB64)) {
		t.Fatalf("PRK = %x, want %x", prk, mustDecodeB64(t, wantPRKB64))
	}

	if !bytes.Equal([]byte("Content-Encoding: aes128gcm\x00"), mustDecodeB64(t, wantCEKInfoB64)) {
		t.Fatalf("cek_info mismatch")
	}
	if !bytes.Equal([]byte("Content-Encoding: nonce\x00"), mustDecodeB64(t, wantNonceInfoB64)) {
		t.Fatalf("nonce_info mismatch")
	}

	cek, nonce, err := deriveCEKAndNonce(ecdhSecret, authSecret, salt, uaPubBytes, asPubBytes)
	if err != nil {
		t.Fatalf("deriveCEKAndNonce: %v", err)
	}
	if !bytes.Equal(cek, mustDecodeB64(t, wantCEKB64)) {
		t.Fatalf("CEK = %x, want %x", cek, mustDecodeB64(t, wantCEKB64))
	}
	if !bytes.Equal(nonce, mustDecodeB64(t, wantNonceB64)) {
		t.Fatalf("NONCE = %x, want %x", nonce, mustDecodeB64(t, wantNonceB64))
	}

	// Reproduce the exact encrypted payload using injectable randomness (salt reader + ephemeral key generator).
	gotBody, err := encryptRFC8291(
		bytes.NewReader(salt),
		func() (*ecdh.PrivateKey, error) { return asPriv, nil },
		uaPub,
		authSecret,
		plaintext,
	)
	if err != nil {
		t.Fatalf("encryptRFC8291: %v", err)
	}

	wantHeader := mustDecodeB64(t, wantHeaderB64)
	wantCiphertext := mustDecodeB64(t, wantCiphertextB64)
	wantBody := mustDecodeB64(t, wantBodyB64)

	if len(gotBody) != 144 {
		t.Fatalf("len(gotBody) = %d, want 144", len(gotBody))
	}
	if !bytes.Equal(gotBody[:headerSize], wantHeader) {
		t.Fatalf("header = %x, want %x", gotBody[:headerSize], wantHeader)
	}
	if !bytes.Equal(gotBody[headerSize:], wantCiphertext) {
		t.Fatalf("ciphertext = %x, want %x", gotBody[headerSize:], wantCiphertext)
	}
	if !bytes.Equal(gotBody, wantBody) {
		t.Fatalf("full encrypted body = %x, want %x", gotBody, wantBody)
	}

	// Round-trip decrypt with the receiver's private key.
	decrypted := decryptRFC8291(t, uaPriv, authSecret, gotBody)
	if string(decrypted) != plaintextStr {
		t.Fatalf("decrypted = %q, want %q", decrypted, plaintextStr)
	}
}

func generateTestVAPIDConfig(t *testing.T) (testConfig, *ecdsa.PrivateKey) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	pubBytes, err := priv.PublicKey.Bytes()
	if err != nil {
		t.Fatalf("PublicKey.Bytes: %v", err)
	}
	privBytes, err := priv.Bytes()
	if err != nil {
		t.Fatalf("PrivateKey.Bytes: %v", err)
	}
	return testConfig{
		pub:  base64.RawURLEncoding.EncodeToString(pubBytes),
		priv: cfgx.NewSecret(base64.RawURLEncoding.EncodeToString(privBytes)),
		sub:  "mailto:push@example.com",
	}, priv
}

func generateTestSubscription(t *testing.T, endpoint string) (string, *ecdh.PrivateKey, []byte) {
	t.Helper()
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ecdh.GenerateKey: %v", err)
	}
	authSecret := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
		t.Fatalf("ReadFull(authSecret): %v", err)
	}
	sub := Subscription{
		Endpoint: endpoint,
		Keys: SubscriptionKeys{
			P256DH: base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(authSecret),
		},
	}
	b, err := json.Marshal(sub)
	if err != nil {
		t.Fatalf("json.Marshal(Subscription): %v", err)
	}
	return string(b), uaPriv, authSecret
}

func verifyVAPIDHeader(t *testing.T, authHeader, expectedAud, expectedSub string, expectedPub *ecdsa.PublicKey, now time.Time) {
	t.Helper()
	if !strings.HasPrefix(authHeader, "vapid ") {
		t.Fatalf("Authorization header %q does not start with 'vapid '", authHeader)
	}
	paramsStr := strings.TrimPrefix(authHeader, "vapid ")
	params := make(map[string]string)
	for _, part := range strings.Split(paramsStr, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) == 2 {
			params[kv[0]] = kv[1]
		}
	}

	token := params["t"]
	keyB64 := params["k"]
	if token == "" || keyB64 == "" {
		t.Fatalf("missing t or k parameter in Authorization header %q", authHeader)
	}

	kBytes, err := decodeBase64URL(keyB64)
	if err != nil {
		t.Fatalf("decode k parameter: %v", err)
	}
	parsedPub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), kBytes)
	if err != nil {
		t.Fatalf("ParseUncompressedPublicKey(k): %v", err)
	}
	if !parsedPub.Equal(expectedPub) {
		t.Fatalf("k parameter public key does not match configured VAPID public key")
	}

	jwtParts := strings.Split(token, ".")
	if len(jwtParts) != 3 {
		t.Fatalf("invalid JWT structure: %d parts", len(jwtParts))
	}

	hdrBytes, err := decodeBase64URL(jwtParts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var hdr struct {
		Typ string `json:"typ"`
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal JWT header: %v", err)
	}
	if hdr.Typ != "JWT" || hdr.Alg != "ES256" {
		t.Fatalf("unexpected JWT header: %+v", hdr)
	}

	claimsBytes, err := decodeBase64URL(jwtParts[1])
	if err != nil {
		t.Fatalf("decode JWT claims: %v", err)
	}
	var claims vapidClaims
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		t.Fatalf("unmarshal JWT claims: %v", err)
	}
	if claims.Aud != expectedAud {
		t.Fatalf("JWT aud = %q, want %q", claims.Aud, expectedAud)
	}
	if claims.Sub != expectedSub {
		t.Fatalf("JWT sub = %q, want %q", claims.Sub, expectedSub)
	}
	expTime := time.Unix(claims.Exp, 0)
	if !expTime.After(now) || expTime.Sub(now) > 24*time.Hour {
		t.Fatalf("JWT exp %v outside (now, now+24h] for now=%v", expTime, now)
	}

	sigBytes, err := decodeBase64URL(jwtParts[2])
	if err != nil || len(sigBytes) != 64 {
		t.Fatalf("invalid ES256 signature bytes (len=%d, err=%v)", len(sigBytes), err)
	}
	r := new(big.Int).SetBytes(sigBytes[:32])
	s := new(big.Int).SetBytes(sigBytes[32:])
	digest := sha256.Sum256([]byte(jwtParts[0] + "." + jwtParts[1]))
	if !ecdsa.Verify(parsedPub, digest[:], r, s) {
		t.Fatalf("VAPID JWT signature failed verification with public key")
	}
}

func TestDeliverRoundTripAndVAPIDVerification(t *testing.T) {
	cfg, vapidPriv := generateTestVAPIDConfig(t)
	fixedNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	var (
		gotMethod          string
		gotPath            string
		gotContentEncoding string
		gotTTL             string
		gotAuth            string
		gotBody            []byte
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentEncoding = r.Header.Get("Content-Encoding")
		gotTTL = r.Header.Get("TTL")
		gotAuth = r.Header.Get("Authorization")
		var err error
		gotBody, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("ReadAll: %v", err)
		}
		w.Header().Set("Location", "/message/123")
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	subJSON, uaPriv, authSecret := generateTestSubscription(t, srv.URL+"/push/sub-1")

	tr, err := New(cfg, WithHTTPClient(srv.Client()), func(o *options) {
		o.now = func() time.Time { return fixedNow }
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	env := messages.Envelope{
		ID:      "0123456789abcdef0123456789abcdef",
		Kind:    "chat.new_message",
		To:      messages.Recipient{Channel: messages.Push, Address: subJSON},
		Subject: "New message",
		Text:    "Hello from Confab",
		Data:    map[string]string{"thread_id": "42", "sender": "alice"},
		// Zero NotAfter -> default 24h (86400s).
	}

	if err := tr.Deliver(context.Background(), env); err != nil {
		t.Fatalf("Deliver: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Fatalf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/push/sub-1" {
		t.Fatalf("path = %q, want /push/sub-1", gotPath)
	}
	if gotContentEncoding != "aes128gcm" {
		t.Fatalf("Content-Encoding = %q, want aes128gcm", gotContentEncoding)
	}
	if gotTTL != "86400" {
		t.Fatalf("TTL = %q, want 86400", gotTTL)
	}

	verifyVAPIDHeader(t, gotAuth, srv.URL, cfg.sub, &vapidPriv.PublicKey, fixedNow)

	decrypted := decryptRFC8291(t, uaPriv, authSecret, gotBody)
	var payload pushPayload
	if err := json.Unmarshal(decrypted, &payload); err != nil {
		t.Fatalf("json.Unmarshal(decrypted): %v", err)
	}
	if payload.Title != env.Subject || payload.Body != env.Text {
		t.Fatalf("payload = %+v, want title=%q body=%q", payload, env.Subject, env.Text)
	}
	if payload.Data["thread_id"] != "42" || payload.Data["sender"] != "alice" {
		t.Fatalf("payload.Data = %+v", payload.Data)
	}

	// Also verify custom NotAfter sets TTL in seconds.
	env.NotAfter = fixedNow.Add(15 * time.Minute)
	if err := tr.Deliver(context.Background(), env); err != nil {
		t.Fatalf("Deliver with NotAfter: %v", err)
	}
	if gotTTL != "900" {
		t.Fatalf("TTL with 15m NotAfter = %q, want 900", gotTTL)
	}
}

func TestDeliverPayloadOver4096BytesIsPermanent(t *testing.T) {
	cfg, _ := generateTestVAPIDConfig(t)
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	subJSON, _, _ := generateTestSubscription(t, srv.URL+"/push/1")
	tr, err := New(cfg, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	secretBody := strings.Repeat("top-secret-payload-", 250) // > 4096 bytes
	env := messages.Envelope{
		To:      messages.Recipient{Channel: messages.Push, Address: subJSON},
		Subject: "Large notification",
		Text:    secretBody,
	}

	err = tr.Deliver(context.Background(), env)
	if err == nil {
		t.Fatal("expected error for oversized payload, got nil")
	}
	if !messages.IsPermanent(err) {
		t.Fatalf("expected Permanent error, got %v", err)
	}
	if messages.IsUndeliverable(err) {
		t.Fatalf("expected Permanent (not Undeliverable), got %v", err)
	}
	if called {
		t.Fatal("server should not be called when encrypted payload exceeds 4096 bytes")
	}
	if strings.Contains(err.Error(), "top-secret-payload") || strings.Contains(err.Error(), cfg.priv.Reveal()) {
		t.Fatalf("error leaked payload or private key: %v", err)
	}
}

func TestDeliverResponseClasses(t *testing.T) {
	cfg, _ := generateTestVAPIDConfig(t)
	fixedNow := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		status            int
		retryAfterHeader  string
		wantNil           bool
		wantPermanent     bool
		wantUndeliverable bool
		wantRetryAfter    bool
		wantDelay         time.Duration
	}{
		{
			name:    "201 Created",
			status:  http.StatusCreated,
			wantNil: true,
		},
		{
			name:              "404 Not Found -> Undeliverable",
			status:            http.StatusNotFound,
			wantPermanent:     true,
			wantUndeliverable: true,
		},
		{
			name:              "410 Gone -> Undeliverable",
			status:            http.StatusGone,
			wantPermanent:     true,
			wantUndeliverable: true,
		},
		{
			name:             "429 Too Many Requests with delta-seconds",
			status:           http.StatusTooManyRequests,
			retryAfterHeader: "120",
			wantRetryAfter:   true,
			wantDelay:        120 * time.Second,
		},
		{
			name:             "503 Service Unavailable with HTTP-date",
			status:           http.StatusServiceUnavailable,
			retryAfterHeader: fixedNow.Add(45 * time.Second).UTC().Format(http.TimeFormat),
			wantRetryAfter:   true,
			wantDelay:        45 * time.Second,
		},
		{
			name:          "400 Bad Request -> Permanent",
			status:        http.StatusBadRequest,
			wantPermanent: true,
		},
		{
			name:          "401 Unauthorized -> Permanent",
			status:        http.StatusUnauthorized,
			wantPermanent: true,
		},
		{
			name:          "403 Forbidden -> Permanent",
			status:        http.StatusForbidden,
			wantPermanent: true,
		},
		{
			name:          "413 Payload Too Large -> Permanent",
			status:        http.StatusRequestEntityTooLarge,
			wantPermanent: true,
		},
		{
			name:   "500 Internal Server Error -> Temporary",
			status: http.StatusInternalServerError,
		},
		{
			name:   "502 Bad Gateway -> Temporary",
			status: http.StatusBadGateway,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfterHeader != "" {
					w.Header().Set("Retry-After", tc.retryAfterHeader)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("sensitive-body-echo-should-never-appear"))
			}))
			defer srv.Close()

			subJSON, _, _ := generateTestSubscription(t, srv.URL+"/push/device")
			tr, err := New(cfg, WithHTTPClient(srv.Client()), func(o *options) {
				o.now = func() time.Time { return fixedNow }
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			env := messages.Envelope{
				To:      messages.Recipient{Channel: messages.Push, Address: subJSON},
				Subject: "secret-title-marker",
				Text:    "secret-body-marker",
			}

			err = tr.Deliver(context.Background(), env)
			if tc.wantNil {
				if err != nil {
					t.Fatalf("Deliver error = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatal("Deliver error = nil, want non-nil")
			}

			if got := messages.IsPermanent(err); got != tc.wantPermanent {
				t.Fatalf("IsPermanent(%v) = %v, want %v", err, got, tc.wantPermanent)
			}
			if got := messages.IsUndeliverable(err); got != tc.wantUndeliverable {
				t.Fatalf("IsUndeliverable(%v) = %v, want %v", err, got, tc.wantUndeliverable)
			}
			delay, hasRetry := messages.RetryDelay(err)
			if hasRetry != tc.wantRetryAfter {
				t.Fatalf("RetryDelay(%v) ok = %v, want %v", err, hasRetry, tc.wantRetryAfter)
			}
			if tc.wantRetryAfter && delay != tc.wantDelay {
				t.Fatalf("RetryDelay(%v) = %v, want %v", err, delay, tc.wantDelay)
			}

			// Errors must never contain the payload or private key.
			msg := err.Error()
			for _, forbidden := range []string{"secret-title-marker", "secret-body-marker", cfg.priv.Reveal(), "sensitive-body-echo"} {
				if strings.Contains(msg, forbidden) {
					t.Fatalf("error %q leaked forbidden string %q", msg, forbidden)
				}
			}
		})
	}
}

func TestDeliverNetworkErrorAndBadSubscription(t *testing.T) {
	cfg, _ := generateTestVAPIDConfig(t)
	tr, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Bad subscription JSON -> Undeliverable.
	err = tr.Deliver(context.Background(), messages.Envelope{
		To:      messages.Recipient{Channel: messages.Push, Address: "not-json"},
		Subject: "secret-title",
		Text:    "secret-body",
	})
	if !messages.IsUndeliverable(err) {
		t.Fatalf("expected Undeliverable for bad subscription JSON, got %v", err)
	}

	// Network error (closed server) -> temporary error.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	subJSON, _, _ := generateTestSubscription(t, srv.URL+"/push/1")
	srv.Close()

	err = tr.Deliver(context.Background(), messages.Envelope{
		To:      messages.Recipient{Channel: messages.Push, Address: subJSON},
		Subject: "secret-title",
		Text:    "secret-body",
	})
	if err == nil {
		t.Fatal("expected network error, got nil")
	}
	if messages.IsPermanent(err) || messages.IsUndeliverable(err) {
		t.Fatalf("expected temporary error for network failure, got %v", err)
	}
	if strings.Contains(err.Error(), "secret-title") || strings.Contains(err.Error(), "secret-body") || strings.Contains(err.Error(), cfg.priv.Reveal()) {
		t.Fatalf("network error leaked secret: %v", err)
	}
}

func TestNewValidationErrorsNeverLeakPrivateKey(t *testing.T) {
	validCfg, _ := generateTestVAPIDConfig(t)
	otherCfg, _ := generateTestVAPIDConfig(t)

	cases := []struct {
		name string
		cfg  Config
	}{
		{"nil config", nil},
		{"bad public key base64", testConfig{pub: "!!!", priv: validCfg.priv, sub: validCfg.sub}},
		{"bad private key base64", testConfig{pub: validCfg.pub, priv: cfgx.NewSecret("not-base64!!!"), sub: validCfg.sub}},
		{"bad private key length", testConfig{pub: validCfg.pub, priv: cfgx.NewSecret("AAAA"), sub: validCfg.sub}},
		{"mismatched key pair", testConfig{pub: validCfg.pub, priv: otherCfg.priv, sub: validCfg.sub}},
		{"empty subscriber", testConfig{pub: validCfg.pub, priv: validCfg.priv, sub: ""}},
		{"invalid subscriber scheme", testConfig{pub: validCfg.pub, priv: validCfg.priv, sub: "http://example.com"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if tc.cfg != nil && tc.cfg.MessagesWebPushVAPIDPrivateKey().Reveal() != "" {
				if strings.Contains(err.Error(), tc.cfg.MessagesWebPushVAPIDPrivateKey().Reveal()) {
					t.Fatalf("error %q leaked private key", err.Error())
				}
			}
		})
	}
}

// A6 (Confab F77): the schema leaves the keys optional, so New is where a
// deployment that sends push learns which ones it lacks.
func TestNewRefusesMissingKeysByName(t *testing.T) {
	cases := map[string]struct {
		cfg  testConfig
		want []string
	}{
		"none":             {testConfig{}, []string{"vapid_public_key", "vapid_private_key", "subscriber"}},
		"only subscriber":  {testConfig{sub: "mailto:ops@example.org"}, []string{"vapid_public_key", "vapid_private_key"}},
		"blank key":        {testConfig{pub: "  ", priv: cfgx.Secret{}, sub: "mailto:ops@example.org"}, []string{"vapid_public_key", "vapid_private_key"}},
		"blank subscriber": {testConfig{pub: "BEl62iUYgUivxIkv69yViEuiBIa-Ib9-SkvMeAtA3LFgDzkrxZJjSgSnfckjBJuBkr3qBUYIHBQFLXYp5Nksh8U", priv: cfgx.NewSecret("  "), sub: "   "}, []string{"vapid_private_key", "subscriber"}},
	}
	for name, c := range cases {
		_, err := New(c.cfg)
		if err == nil {
			t.Errorf("%s: New accepted an unconfigured Web Push", name)
			continue
		}
		if !strings.Contains(err.Error(), "not configured") {
			t.Errorf("%s: error %q doesn't say it isn't configured", name, err)
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), "messages.webpush."+w) {
				t.Errorf("%s: error %q doesn't name %s", name, err, w)
			}
		}
		// A key that is set isn't named.
		for _, w := range []string{"vapid_public_key", "vapid_private_key", "subscriber"} {
			named := false
			for _, x := range c.want {
				named = named || x == w
			}
			if !named && strings.Contains(err.Error(), "messages.webpush."+w) {
				t.Errorf("%s: error %q names %s, which is set", name, err, w)
			}
		}
	}
}
