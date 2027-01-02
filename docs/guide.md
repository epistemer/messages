# Developer Guide

This guide walks through common tasks when integrating `github.com/epistemer/messages`
into an application. Every runnable snippet below is compiled and executed as an
`Example` test in [docs_test.go](../docs_test.go). For the complete specification,
see [docs/interface.md](interface.md).

---

## 1. Declaring kinds and `i18n` keys

Every text a recipient reads is an `i18n.Key` declared at package level, and
every message kind is declared at package level with `messages.Declare(messages.Spec[D]{...})`.
Type parameter `D` is used only at declaration time; `Kind.With(d)` binds the
payload and returns a non-generic `messages.Message`.

At `Send`, `messages` attaches the recipient's locale to the context via
`i18n.WithContext(ctx, tr, tr.Match(to.Locale))` and renders only the parts
used by `to.Channel`:

- **`messages.Email`**: calls `Subject`, `Text`, and `HTML` (if non-nil).
- **`messages.SMS`**: calls `Text` only (`Subject`, `HTML`, and `Data` are not called).
- **`messages.Push`**: calls `Subject` (notification title), `Text` (body), and `Data` (if non-nil).

`messages.EmailLayout(appTitle, heading, body, highlight)` returns a `messages.Renderer`
that wraps an email's heading, body paragraph, and optional monospace highlight
(always `<div dir="ltr">`) in an inline-styled HTML document whose `lang` and
`dir` (`ltr` or `rtl`) follow `i18n.Code(ctx).RTL`. Any `templ.Component` also
satisfies `messages.Renderer` directly without importing `templ`.

```go
var (
	L10nAppTitle = i18n.Key("guide.branding.title", "Confab")

	L10nOrderShippedSubject = i18n.Key("guide.order_shipped.subject", "Order %s has shipped")
	L10nOrderShippedText    = i18n.Key("guide.order_shipped.text", "Order %s is on its way. Track it at %s")

	L10nSignInCodeSubject = i18n.Key("guide.sign_in_code.subject", "Your sign-in code")
	L10nSignInCodeText    = i18n.Key("guide.sign_in_code.text", "Your sign-in code is %s.")

	L10nChatAlertSubject = i18n.Key("guide.chat_alert.subject", "New message from %s")
	L10nChatAlertText    = i18n.Key("guide.chat_alert.text", "%s sent you a message.")
)

type OrderShippedData struct {
	OrderID     string
	TrackingURL string
}

var OrderShipped = messages.Declare(messages.Spec[OrderShippedData]{
	Key:      "shop.order_shipped",
	Channels: messages.Email | messages.SMS,
	Subject: func(ctx context.Context, d OrderShippedData) string {
		return L10nOrderShippedSubject.T(ctx, d.OrderID)
	},
	Text: func(ctx context.Context, d OrderShippedData) string {
		return L10nOrderShippedText.T(ctx, d.OrderID, d.TrackingURL)
	},
	HTML: func(ctx context.Context, d OrderShippedData) messages.Renderer {
		return messages.EmailLayout(
			L10nAppTitle,
			L10nOrderShippedSubject.T(ctx, d.OrderID),
			L10nOrderShippedText.T(ctx, d.OrderID, d.TrackingURL),
			d.TrackingURL,
		)
	},
})
```

Sending `OrderShipped` across `Email` (in Arabic) and `SMS` (in English):

```go
func Example_declare() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	smsOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithTransport(messages.SMS, smsOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	msg := OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-42",
		TrackingURL: "https://confab.example/track/ORD-42",
	})

	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
		Name:    "Sara",
		Locale:  "ar",
	}, msg)
	if err != nil {
		panic(err)
	}
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.SMS,
		Address: "+201001234567",
		Locale:  "en",
	}, msg)
	if err != nil {
		panic(err)
	}
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	emailEnv := emailOut.Sent()[0]
	smsEnv := smsOut.Sent()[0]
	fmt.Println("email subject names the order:", strings.Contains(emailEnv.Subject, "ORD-42"))
	fmt.Println("email subject is translated:", emailEnv.Subject != L10nOrderShippedSubject.T(ctx, "ORD-42"))
	fmt.Println("email has RTL HTML:", strings.Contains(emailEnv.HTML, `dir="rtl"`))
	fmt.Println("sms text:", smsEnv.Text)
	// Output:
	// email subject names the order: true
	// email subject is translated: true
	// email has RTL HTML: true
	// sms text: Order ORD-42 is on its way. Track it at https://confab.example/track/ORD-42
}
```

---

## 2. Secrets: what never touches disk and the `Lost` state

Because `bbolt` uses copy-on-write pages, values deleted from a bucket remain in
freed leaf pages on disk until later transactions overwrite them or the file is
compacted. Any message kind that carries a bearer secret (a sign-in code,
recovery code, password reset link, or invitation link) must be declared with
`Secret: true`:

```go
type SignInCodeData struct {
	Code string
}

var SignInCode = messages.Declare(messages.Spec[SignInCodeData]{
	Key:      "auth.sign_in_code",
	Channels: messages.Email | messages.SMS,
	Secret:   true,
	Subject: func(ctx context.Context, _ SignInCodeData) string {
		return L10nSignInCodeSubject.T(ctx)
	},
	Text: func(ctx context.Context, d SignInCodeData) string {
		return L10nSignInCodeText.T(ctx, d.Code)
	},
})
```

For a `Secret: true` kind:

1. **Never written to `bbolt`.** Neither its rendered envelope nor its recipient
   address is ever persisted to the database file.
2. **Requires `NotAfter`.** Calling `Send` without a non-zero `.NotAfter(t)`
   fails synchronously with `messages.ErrMissingDeadline`.
3. **Transitions to `Lost` on shutdown.** When `m.Run(ctx)` stops (because `ctx`
   was cancelled), it waits up to `MessagesAttemptTimeout()` for in-flight
   deliveries to complete, then marks any remaining queued secret message in
   memory as `messages.Lost`, clears its body, and emits an `Event{State: messages.Lost}`
   to the configured `Recorder`.

```go
func Example_secrets() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	emailOut := messagestest.New()
	var events []messages.Event

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithClock(clock.Now),
		messages.WithLogger(quietLogger()),
		messages.WithRecorder(messages.RecorderFunc(func(_ context.Context, e messages.Event) {
			events = append(events, e)
		})),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	to := messages.Recipient{Channel: messages.Email, Address: "sara@confab.example"}

	// A Secret kind without NotAfter is rejected synchronously at Send.
	_, err = m.Send(ctx, to, SignInCode.With(SignInCodeData{Code: "123456"}))
	fmt.Println("missing deadline:", errors.Is(err, messages.ErrMissingDeadline))

	// Schedule a secret message in the future, then stop Run before it is due.
	id, err := m.Send(ctx, to, SignInCode.With(SignInCodeData{Code: "123456"}).
		NotBefore(clock.Now().Add(time.Minute)).
		NotAfter(clock.Now().Add(5*time.Minute)))
	if err != nil {
		panic(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	cancel()
	_ = m.Run(runCtx)

	rec, err := m.Record(ctx, id)
	if err != nil {
		panic(err)
	}
	fmt.Println("state after Run stops:", rec.State)
	fmt.Println("recorder event:", events[0].State)
	// Output:
	// missing deadline: true
	// state after Run stops: lost
	// recorder event: lost
}
```

---

## 3. Sending to several devices with `Each`

In `messages`, one `Recipient` is always one destination on one channel (for
example, a single Web Push device subscription). When a user has several
registered devices, call `m.Each(ctx, recipients, msg)`.

`Each` calls `m.Send` for each recipient in order, returns an index-aligned
`[]messages.ID` slice (with `""` at any failed index), and joins any validation
or queuing errors with `errors.Join` so one invalid device entry never aborts
queuing for the user's remaining devices:

```go
type ChatAlertData struct {
	Sender string
	RoomID string
}

var ChatAlert = messages.Declare(messages.Spec[ChatAlertData]{
	Key:      "chat.alert",
	Channels: messages.Push,
	Subject: func(ctx context.Context, d ChatAlertData) string {
		return L10nChatAlertSubject.T(ctx, d.Sender)
	},
	Text: func(ctx context.Context, d ChatAlertData) string {
		return L10nChatAlertText.T(ctx, d.Sender)
	},
	Data: func(_ context.Context, d ChatAlertData) map[string]string {
		return map[string]string{"room_id": d.RoomID}
	},
})
```

```go
func Example_each() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	pushOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Push, pushOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	devices := []messages.Recipient{
		{Channel: messages.Push, Address: `{"endpoint":"https://push.example/d1"}`},
		{Channel: messages.Push, Address: ""}, // invalid empty token
		{Channel: messages.Push, Address: `{"endpoint":"https://push.example/d2"}`},
	}

	ids, err := m.Each(ctx, devices, ChatAlert.With(ChatAlertData{
		Sender: "Omar",
		RoomID: "room-7",
	}))
	fmt.Println("partial error:", errors.Is(err, messages.ErrInvalidAddress))
	fmt.Println("assigned slots:", ids[0] != "", ids[1] != "", ids[2] != "")

	_ = m.Flush(ctx)
	fmt.Println("delivered count:", len(pushOut.Sent()))
	// Output:
	// partial error: true
	// assigned slots: true false true
	// delivered count: 2
}
```

---

## 4. Push with `webpush`

The nested module `github.com/epistemer/messages/webpush` implements Web Push
delivery over RFC 8030, RFC 8291 (`aes128gcm` payload encryption), and RFC 8292
(VAPID ES256 authentication) using the Go standard library.

1. **VAPID configuration (`webpush.Config`).** The schema leaves the three keys optional (A6), so only the command that sends push needs them: `webpush.New` fails at start, naming the missing ones. Provide a base64url-encoded
   uncompressed P-256 public key (`MessagesWebPushVAPIDPublicKey()`), a
   base64url-encoded 32-byte P-256 private key (`MessagesWebPushVAPIDPrivateKey()`),
   and a `mailto:` or `https:` contact URI (`MessagesWebPushSubscriber()`), then
   register the transport with `messages.WithTransport(messages.Push, wp)`:
   ```go
   wp, err := webpush.New(cfg)
   if err != nil {
   	return err
   }
   m, err := messages.New(db, cfg, tr, messages.WithTransport(messages.Push, wp))
   ```
2. **Subscription JSON in `Recipient.Address`.** Store the browser's W3C
   `PushSubscription.toJSON()` payload (`webpush.Subscription` with `endpoint`,
   `keys.p256dh`, and `keys.auth`) as the `Recipient.Address` string. At delivery
   time, `webpush.Transport` encrypts `{"title": e.Subject, "body": e.Text, "data": e.Data}`
   (refusing encrypted payloads over 4096 bytes as `messages.Permanent`) and sets
   the HTTP `TTL` header from `Envelope.NotAfter` (defaulting to 24 hours when
   `NotAfter` is zero).
3. **Removing dead subscriptions through `Recorder`.** When a push service
   responds with HTTP `404 Not Found` or `410 Gone` (or when the stored
   subscription JSON is malformed), `webpush.Transport` returns
   `messages.Undeliverable(err)`. The delivery loop marks the message `Failed`
   with `Reason: messages.ReasonUndeliverable` and populates `Event.Address`
   with the full `Recipient.Address` string (the only event reason that includes
   `Event.Address`) so the app's `Recorder` can delete the dead subscription:

```go
func Example_pushRecorder() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	deadSub := `{"endpoint":"https://push.example/gone","keys":{"p256dh":"...","auth":"..."}}`
	var removed []string

	// Transport simulates a push service returning HTTP 410 Gone (messages.Undeliverable).
	pushTr := messages.TransportFunc(func(_ context.Context, _ messages.Envelope) error {
		return messages.Undeliverable(errors.New("webpush: subscription gone (HTTP 410)"))
	})

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Push, pushTr),
		messages.WithLogger(quietLogger()),
		messages.WithRecorder(messages.RecorderFunc(func(_ context.Context, e messages.Event) {
			if e.Channel == messages.Push && e.Reason == messages.ReasonUndeliverable {
				removed = append(removed, e.Address)
			}
		})),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Push,
		Address: deadSub,
	}, ChatAlert.With(ChatAlertData{Sender: "Omar", RoomID: "room-7"}))
	if err != nil {
		panic(err)
	}
	_ = m.Flush(ctx)

	fmt.Println("removed dead subscription:", len(removed) == 1 && removed[0] == deadSub)
	// Output:
	// removed dead subscription: true
}
```

### 4.1 Push to Android and iOS apps with `fcm`

The nested module `github.com/epistemer/messages/fcm` sends through Firebase Cloud
Messaging. `Recipient.Address` is the registration token that Firebase gives the app.

```go
push, err := fcm.New(cfg) // messagesschema.FCM(): messages.fcm.key, the service account's key file
if err != nil {
	return err
}
m, err := messages.New(db, cfg, tr, messages.WithTransport(messages.Push, push))
```

Where people type the key on a page while the app runs, keep it sealed in the app's own
store and pass `fcm.WithKey`, which is asked for each message. Check what they typed with
`fcm.CheckKey`: its `ErrKey` is public. Until there is a key, messages wait and are tried
again, so don't let people choose push without one.

A token that Firebase no longer knows is `messages.Undeliverable`, and reaches the
`Recorder` as above. A key that is refused never is, whatever it is refused for.

---

## 5. Delivery guarantees: at-least-once and duplicates

Ordinary messages (`Secret: false`) have **at-least-once** delivery semantics:

- `Send` commits the record and rendered envelope to the `bbolt` outbox before
  returning.
- Before calling `Transport.Deliver`, a worker claims the message in `bbolt` by
  incrementing `Record.Attempts` and setting a claim lease
  (`now + MessagesAttemptTimeout()`).
- If the process crashes after `Transport.Deliver` succeeds on the wire but
  before the post-delivery `bbolt` transaction marks the record `Sent`, another
  attempt will run once the claim lease expires.
- Across all retry attempts for a given message, `Envelope.ID` (128-bit hex ID,
  for SMS provider idempotency headers) and `Envelope.MessageID`
  (`<id@domain>`, for RFC 5322 email deduplication) remain identical, while
  `Envelope.Attempt` increments (`1`, `2`, ...):

```go
func Example_deliveryGuarantees() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	emailOut := messagestest.New()
	emailOut.Fail(errors.New("temporary network timeout"))

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithClock(clock.Now),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-99",
		TrackingURL: "https://confab.example/track/ORD-99",
	}))
	if err != nil {
		panic(err)
	}

	// Attempt 1 fails with a temporary error and schedules a retry backoff.
	_ = m.Flush(ctx)

	// Advance past the 1s first-retry backoff and flush again.
	clock.Advance(2 * time.Second)
	_ = m.Flush(ctx)

	env := emailOut.Sent()[0]
	fmt.Println("attempt:", env.Attempt)
	fmt.Println("stable ID:", env.ID == id)
	fmt.Println("stable Message-ID:", env.MessageID == "<"+string(id)+"@confab.example>")
	// Output:
	// attempt: 2
	// stable ID: true
	// stable Message-ID: true
}
```

### Why a message wasn't sent

`Record` has the reason of a `Failed` message, so whoever asks again can tell what is
for nothing from what may work now:

```go
r, err := m.Record(ctx, id)
switch {
case r.State == messages.Failed && (r.Reason == messages.ReasonUndeliverable || r.Reason == messages.ReasonPermanent):
	// refused for good: another address, not another try
case r.State == messages.Failed, r.State == messages.Expired:
	// a fault outlasted the tries, or the time ran out: a new message may arrive
}
```

`Reason` is `""` where it isn't known: a version before this field stopped the message.
What the provider wrote is nowhere in the outbox, because it may hold the address.

### When the caller must know: `Deliver`

`Send` returns when the message is queued. A job that keeps a record ("sent", "not
sent") needs the answer, and repeats by itself. For it, `Deliver` gives the message
to the transport once, now, and returns what the transport said:

```go
func Example_deliver() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	mail := func() string {
		err := m.Deliver(context.Background(), messages.Recipient{
			Channel: messages.Email,
			Address: "sara@confab.example",
		}, OrderShipped.With(OrderShippedData{
			OrderID:     "ORD-99",
			TrackingURL: "https://confab.example/track/ORD-99",
		}))
		switch wait, _ := messages.RetryDelay(err); {
		case err == nil:
			return "sent"
		case messages.IsPermanent(err):
			return "not sent, and never will be" // in a job: jobs.Permanent(err)
		case wait > 0:
			return "again in " + wait.String() // in a job: jobs.RetryAfter(wait, err)
		default:
			return "try again" // in a job: return err
		}
	}

	emailOut.Fail(messages.RetryAfter(time.Minute, errors.New("too many messages")))
	fmt.Println(mail())
	fmt.Println(mail())
	emailOut.Fail(messages.Undeliverable(errors.New("no such user")))
	fmt.Println(mail())
	// Output:
	// again in 1m0s
	// sent
	// not sent, and never will be
}
```

- Nothing is stored, for a `Secret` kind or any other: no `Record`, no retry, and
  no `Event`, so remove a dead address yourself when `messages.IsUndeliverable(err)`.
- If the answer is lost the message may have arrived, and the next call sends
  another one with a new `Envelope.ID`. Use it for messages that may come twice.
- Never call it in a web request that answers the public, or in a transaction: a
  mail server may take the whole `attempt_timeout`.
- The error may hold the address: the provider wrote it. A job's `LastError` is
  shown to staff.
- For auth's own messages, give the job a Sender made with
  `authmessages.WithDeliver()`. Never use that Sender for sign-in or recovery
  pages: the longer wait would tell a stranger which addresses have an account.

### Upgrading an outbox from v0.2

The outbox stores protobuf records, with a layout version in the `meta`
bucket (ADR 0006). v0.1 and v0.2 stored JSON. The first `messages.New` on
v0.3 or later upgrades such a file in place, in one write transaction. Queued
messages keep their attempts, claim lease, backoff, schedule and deadline, so
at-least-once delivery holds across the upgrade. Nothing else is needed.

- If a value in the file isn't one v0.2 wrote, `New` returns an error that
  names it and changes nothing. Move the file aside to start a new outbox.
- `New` also refuses a file that a newer version of messages wrote.
- There is no way back: v0.2 can't read protobuf, and fails every queued
  message with `corrupt_record`. Copy the file before the first start if you
  might return.

---

## 6. Configuration through `messagesschema` in a `cfgx` schema

The nested module `github.com/epistemer/messages/messagesschema` provides
`cfgx/dsl` schema fragments with every group and initialism key pinned via
`GoName`, so the generated `settings` struct satisfies `messages.Config`,
`smtp.Config`, `dir.Config`, `wire.EmailConfig`, and `webpush.Config` regardless
of the app's `App.Initialisms`:

```go
var Messages = messagesschema.Group(
	messagesschema.SMTP(),
	messagesschema.Dir(),
	messagesschema.WebPush(),
)

var Serve = dsl.Command("Serve").Uses(Messages)
```

At startup, pass the generated settings to `wire.NewEmailTransport(cfg, logger)`
to build either `*smtp.Transport` (when `messages.email.transport` is `"smtp"`)
or `*dir.Transport` (when `"dir"`):

```go
func Example_wire() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailTr, err := wire.NewEmailTransport(cfg, quietLogger())
	if err != nil {
		panic(err)
	}
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailTr),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-10",
		TrackingURL: "https://confab.example/track/ORD-10",
	}))
	if err != nil {
		panic(err)
	}
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	_, statErr := os.Stat(filepath.Join(cfg.MessagesDirPath(), string(id)+".eml"))
	fmt.Println("wrote .eml file:", statErr == nil)
	// Output:
	// wrote .eml file: true
}
```

---

## 7. Writing a custom SMS transport over HTTP

To integrate an external SMS gateway, implement `messages.Transport`
(`Deliver(ctx context.Context, e messages.Envelope) error`). Use `e.ID` as the
provider's idempotency key and classify errors with the three error markers:

- **`messages.Undeliverable(err)`**: the destination phone number is unallocated
  or permanently rejected (stops retrying, sets `ReasonUndeliverable`, and passes
  `Event.Address` to `Recorder`).
- **`messages.RetryAfter(d, err)`**: the gateway returned HTTP `429` or `503`
  (retries after at least duration `d`, or exponential backoff if larger).
- **`messages.Permanent(err)`**: a non-retryable configuration or request error
  such as bad API credentials (`401`/`403`) or invalid sender ID (stops retrying
  and sets `ReasonPermanent`).
- **Any other non-nil `error`**: treated as a temporary failure (such as a `5xx`
  response or network timeout) and retried with exponential backoff.

```go
type smsHTTPTransport struct {
	endpoint string
	apiKey   string
	client   *http.Client
}

func (t *smsHTTPTransport) Deliver(ctx context.Context, e messages.Envelope) error {
	payload, err := json.Marshal(map[string]string{
		"to":   e.To.Address,
		"body": e.Text,
	})
	if err != nil {
		return messages.Permanent(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return messages.Permanent(err)
	}
	req.Header.Set("Authorization", "Bearer "+t.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", string(e.ID))

	resp, err := t.client.Do(req)
	if err != nil {
		return err // temporary network failure: retry with backoff
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return messages.Undeliverable(fmt.Errorf("sms: unallocated number (HTTP %d)", resp.StatusCode))
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		var wait time.Duration
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			wait = time.Duration(secs) * time.Second
		}
		return messages.RetryAfter(wait, fmt.Errorf("sms: rate limited (HTTP %d)", resp.StatusCode))
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return messages.Permanent(fmt.Errorf("sms: request rejected (HTTP %d)", resp.StatusCode))
	default:
		return fmt.Errorf("sms: upstream failure (HTTP %d)", resp.StatusCode)
	}
}

func Example_customSMSTransport() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			To string `json:"to"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.To {
		case "+201000000000":
			w.WriteHeader(http.StatusNotFound)
		case "+201000000001":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		case "+201000000002":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	tr := &smsHTTPTransport{
		endpoint: srv.URL,
		apiKey:   "test-key",
		client:   srv.Client(),
	}
	ctx := context.Background()

	errGone := tr.Deliver(ctx, messages.Envelope{
		ID:   "0123456789abcdef0123456789abcdef",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201000000000"},
		Text: "Hello",
	})
	errRate := tr.Deliver(ctx, messages.Envelope{
		ID:   "0123456789abcdef0123456789abcdef",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201000000001"},
		Text: "Hello",
	})
	errAuth := tr.Deliver(ctx, messages.Envelope{
		ID:   "0123456789abcdef0123456789abcdef",
		To:   messages.Recipient{Channel: messages.SMS, Address: "+201000000002"},
		Text: "Hello",
	})

	delay, hasDelay := messages.RetryDelay(errRate)
	fmt.Println("404 undeliverable:", messages.IsUndeliverable(errGone), "permanent:", messages.IsPermanent(errGone))
	fmt.Println("429 retry delay:", hasDelay, delay)
	fmt.Println("401 permanent:", messages.IsPermanent(errAuth), "undeliverable:", messages.IsUndeliverable(errAuth))
	// Output:
	// 404 undeliverable: true permanent: true
	// 429 retry delay: true 30s
	// 401 permanent: true undeliverable: false
}
```

---

### Stopping a server: drain requests first, then the loop

Give `Run` its own context and cancel it only after the HTTP server has
finished its in-flight requests, so a code sent by a request that is still
completing is queued before the loop stops (Confab F43):

```go
runCtx, stopRun := context.WithCancel(context.Background())
done := make(chan struct{})
go func() { defer close(done); _ = m.Run(runCtx) }()

<-ctx.Done() // the signal context
_ = srv.Shutdown(shutdownCtx) // in-flight requests finish and may Send
stopRun()                     // now the loop drains and returns
<-done
```

Open the outbox file with `messages.OpenOutbox(cfg)` (cfg has
`MessagesOutbox() string`; `messagesschema` generates it as `messages.outbox`,
default `messages.db`), and close it after `done`.

`messages.New` accepts a nil translator: texts are then rendered from their
keys' English defaults. A one-shot command that sends nothing in a person's
language (a `seed` command) can pass nil.

## 8. CLI commands that must call `Flush`

`m.Send` only validates, renders, and queues a message; it never waits for
delivery. Long-running server processes run `m.Run(ctx)` in the background, but
one-shot CLI commands (such as an admin CLI tool that invites a user or sends a
test email) exit immediately after queuing unless they call `m.Flush(ctx)`.

Note that only one process may open the outbox `bbolt.DB` file at a time. When a
one-shot CLI command opens the outbox directly while the server is not running,
it must call `m.Flush(ctx)` before closing the database; `Secret: true` messages
in particular live only in memory and would be lost when the CLI process exits:

```go
func Example_cliFlush() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	id, err := m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-77",
		TrackingURL: "https://confab.example/track/ORD-77",
	}))
	if err != nil {
		panic(err)
	}

	// A one-shot CLI command does not start m.Run; it calls m.Flush before exiting.
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	rec, err := m.Record(ctx, id)
	if err != nil {
		panic(err)
	}
	fmt.Println("state after Flush:", rec.State, "attempts:", rec.Attempts)
	// Output:
	// state after Flush: sent attempts: 1
}
```

---

## 9. Compacting the outbox

When an ordinary message reaches a terminal state (`Sent`, `Failed`, `Expired`,
or `Cancelled`), its entry in the `bodies` bucket is deleted in the same `bbolt`
write transaction, leaving only a bodyless and addressless `Record` in `records`
until `MessagesRetention()` pruning. Because `bbolt` is copy-on-write, freed
leaf pages remain in the database file until reused by later writes or compacted.

### When the app forgets somebody

The record that stays holds no address, but it holds the tag of `WithSubject`, and a
message that still waits is stored whole. `m.Erase(ctx, subject)` removes both, for every
message with that tag:

```go
n, err := m.Erase(ctx, "customer:42") // what was sent with .WithSubject("customer:42")
```

What waits is never sent, what is being sent at the moment isn't tried again, and the
`Recorder` is told of neither. Stop sending to them first, and call it again after an
error. Messages without a tag aren't found, so tag them all, with a tag that says what
kind of id it is: with a bare `42`, staff member 42 would be erased with customer 42.

To reclaim disk space and scrub freed pages, open a destination `*bbolt.DB`,
call `m.Compact(dst)`, close both handles (after stopping `Run`), and replace
the old file with the compacted one:

```go
func Example_compact() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	emailOut := messagestest.New()
	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-88",
		TrackingURL: "https://confab.example/track/ORD-88",
	}))
	if err != nil {
		panic(err)
	}
	if err := m.Flush(ctx); err != nil {
		panic(err)
	}

	compactPath := filepath.Join(filepath.Dir(db.Path()), "messages.compact.db")
	dst, err := bbolt.Open(compactPath, 0o600, nil)
	if err != nil {
		panic(err)
	}
	if err := m.Compact(dst); err != nil {
		panic(err)
	}
	if err := dst.Close(); err != nil {
		panic(err)
	}

	info, err := os.Stat(compactPath)
	fmt.Println("compacted file created:", err == nil && info.Size() > 0)
	// Output:
	// compacted file created: true
}
```

---

## 10. Testing with `messagestest`

`github.com/epistemer/messages/messagestest` provides:

- **`messagestest.New()`**: an in-memory `Outbox` implementing `messages.Transport`
  that records delivered envelopes (`out.Sent()`) and can inject failures via
  `out.Fail(err)`.
- **`messagestest.NewClock(t0)`**: a thread-safe deterministic clock whose
  `clock.Now` function passes to `messages.WithClock(clock.Now)` and advances
  with `clock.Advance(d)` to test `NotBefore`, `NotAfter`, retry backoff, claim
  leases, and retention pruning without sleeping.
- **`messagestest.Flush(t, m)`**: calls `m.Flush(t.Context())` and fails `t` on
  error.
- **`messagestest.AssertSent(t, out, kind, to)`**: asserts that at least one
  envelope with `Kind == kind` and `To.Address == to` was delivered to `out` and
  returns the most recently delivered matching `messages.Envelope`.

```go
func Example_messagestest() {
	db, tr, cfg, cleanup := openExampleEnv()
	defer cleanup()

	var t testing.TB = exampleTB{}
	clock := messagestest.NewClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	emailOut := messagestest.New()

	m, err := messages.New(db, cfg, tr,
		messages.WithTransport(messages.Email, emailOut),
		messages.WithClock(clock.Now),
		messages.WithLogger(quietLogger()),
	)
	if err != nil {
		panic(err)
	}

	ctx := context.Background()
	_, err = m.Send(ctx, messages.Recipient{
		Channel: messages.Email,
		Address: "sara@confab.example",
	}, OrderShipped.With(OrderShippedData{
		OrderID:     "ORD-55",
		TrackingURL: "https://confab.example/track/ORD-55",
	}).NotBefore(clock.Now().Add(10*time.Minute)))
	if err != nil {
		panic(err)
	}

	clock.Advance(10 * time.Minute)
	messagestest.Flush(t, m)

	env := messagestest.AssertSent(t, emailOut, OrderShipped.Key(), "sara@confab.example")
	fmt.Println("asserted kind:", env.Kind, "subject:", env.Subject)
	// Output:
	// asserted kind: shop.order_shipped subject: Order ORD-55 has shipped
}
```

---

## 11. `authmessages` wiring for `auth`

The nested module `github.com/epistemer/messages/authmessages` implements
`auth.Sender` for all eight authentication message kinds emitted by
`github.com/epistemer/auth` (`MsgSignInCode`, `MsgRecoveryCode`,
`MsgRecoveryLink`, `MsgInvitation`, `MsgPasswordChanged`, `MsgNewDevice`,
`MsgFactorAdded`, `MsgFactorRemoved`) across `messages.Email | messages.SMS`.

- The four code and link kinds are declared with `Secret: true` and schedule
  `NotAfter(am.Expires)`, so authentication codes and tokens never touch disk.
- The four security notice kinds are declared with `Secret: false` and persist
  in the `bbolt` outbox for durable at-least-once delivery.
- `authmessages.Links` builds the application URLs for `Recovery` and
  `Invitation` tokens. Either builder may be `nil` if the app does not use that
  flow yet; sending that kind then returns `authmessages.ErrMissingLinkBuilder`.
- The page a link opens only renders a POST form; the app calls auth's
  `Follow` or `Accept` in the POST, because a GET never changes state
  (neozp D9).
- `authmessages.WithLocale(fn)` resolves a user's preferred BCP 47 locale tag by
  `auth.UserID`; returning `""` (or omitting `WithLocale`) falls back to
  `i18n.Code(ctx).Code`, then the translator's default locale.
- `authmessages.WithTitle(appTitle)` passes the application's brand title
  (`i18n.Ter`, such as `branding.title`) to `messages.EmailLayout` for HTML
  emails.

```go
var BrandingTitle = i18n.Key("branding.title", "Confab")

func newAuthSender(m *messages.Messages, baseURL string, userLocale func(context.Context, auth.UserID) (string, error)) (auth.Sender, error) {
	return authmessages.New(m, authmessages.Links{
		Recovery: func(_ context.Context, token string) (string, error) {
			return baseURL + "/recover?token=" + url.QueryEscape(token), nil
		},
		Invitation: func(_ context.Context, token string) (string, error) {
			return baseURL + "/accept-invite?token=" + url.QueryEscape(token), nil
		},
	},
		authmessages.WithLocale(userLocale),
		authmessages.WithTitle(BrandingTitle),
	)
}
```
