package messages

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/epistemer/errors"
	"github.com/epistemer/i18n"
	"go.etcd.io/bbolt"
)

const defaultBucketName = "messages"

var e164Pattern = regexp.MustCompile(`^\+[1-9][0-9]{6,14}$`)

// Messages renders messages, manages the bbolt outbox and in-memory secret queue, and runs the delivery loop.
type Messages struct {
	db         *bbolt.DB
	cfg        Config
	tr         *i18n.Translator
	log        *slog.Logger
	now        func() time.Time
	topBucket  []byte
	transports map[Channel]Transport
	recorder   Recorder
	wake       map[Channel]chan struct{}

	mu      sync.Mutex
	running bool
	seq     uint64
	kinds   map[string]*kindToken
	secrets map[ID]*memItem
}

type options struct {
	transports map[Channel]Transport
	recorder   Recorder
	logger     *slog.Logger
	now        func() time.Time
	bucket     string
}

// Option configures a Messages instance at New.
type Option func(*options)

// WithTransport registers t as the transport for a single channel (Email, SMS, or Push).
func WithTransport(ch Channel, t Transport) Option {
	return func(o *options) {
		if !ch.isSingle() {
			return
		}
		if t == nil {
			delete(o.transports, ch)
			return
		}
		o.transports[ch] = t
	}
}

// WithRecorder registers r to receive terminal delivery events and Undeliverable address notifications.
func WithRecorder(r Recorder) Option {
	return func(o *options) {
		o.recorder = r
	}
}

// WithLogger sets the slog.Logger used for operational logs (default slog.Default()).
func WithLogger(l *slog.Logger) Option {
	return func(o *options) {
		if l != nil {
			o.logger = l
		}
	}
}

// WithClock overrides time.Now for NotBefore, NotAfter, claim leases, backoff, and retention pruning.
func WithClock(now func() time.Time) Option {
	return func(o *options) {
		if now != nil {
			o.now = now
		}
	}
}

// WithBucket overrides the top-level bbolt bucket name (default "messages").
func WithBucket(name string) Option {
	return func(o *options) {
		o.bucket = name
	}
}

// New opens or creates the outbox buckets in db, validates cfg, and returns a Messages instance.
// It fails if db is nil or cfg is nil or invalid. A nil tr is allowed: texts are then rendered
// from their keys' English defaults, in no particular locale (A4, F39).
// New upgrades an outbox that messages v0.1 or v0.2 wrote to protobuf records in place, and
// fails, changing nothing, on one it can't read or a newer version wrote (A5, ADR 0006).
func New(db *bbolt.DB, cfg Config, tr *i18n.Translator, opts ...Option) (*Messages, error) {
	if db == nil {
		return nil, errors.New("messages: db is nil")
	}
	if cfg == nil {
		return nil, errors.New("messages: cfg is nil")
	}
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}

	o := options{
		transports: make(map[Channel]Transport),
		logger:     slog.Default(),
		now:        time.Now,
		bucket:     defaultBucketName,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if o.bucket == "" {
		return nil, errors.New("messages: bucket name is empty")
	}

	topBucket := []byte(o.bucket)
	err := db.Update(func(tx *bbolt.Tx) error {
		root, err := tx.CreateBucketIfNotExists(topBucket)
		if err != nil {
			return err
		}
		if _, err := root.CreateBucketIfNotExists(recordsBucket); err != nil {
			return err
		}
		if _, err := root.CreateBucketIfNotExists(bodiesBucket); err != nil {
			return err
		}
		if _, err := root.CreateBucketIfNotExists(metaBucket); err != nil {
			return err
		}
		return openLayout(root)
	})
	if err != nil {
		return nil, err
	}

	wake := make(map[Channel]chan struct{}, len(o.transports))
	for ch := range o.transports {
		wake[ch] = make(chan struct{}, 1)
	}

	return &Messages{
		db:         db,
		cfg:        cfg,
		tr:         tr,
		log:        o.logger,
		now:        o.now,
		topBucket:  topBucket,
		transports: o.transports,
		recorder:   o.recorder,
		wake:       wake,
		kinds:      make(map[string]*kindToken),
		secrets:    make(map[ID]*memItem),
	}, nil
}

func validateConfig(cfg Config) error {
	if cfg.MessagesRetryAttempts() <= 0 {
		return errors.New("messages: retry.attempts must be positive")
	}
	if cfg.MessagesRetryMaxAge() <= 0 {
		return errors.New("messages: retry.max_age must be positive")
	}
	if cfg.MessagesAttemptTimeout() <= 0 {
		return errors.New("messages: attempt_timeout must be positive")
	}
	if cfg.MessagesRetention() <= 0 {
		return errors.New("messages: retention must be positive")
	}
	if cfg.MessagesMaxSize() <= 0 {
		return errors.New("messages: max_size must be positive")
	}
	return nil
}

func (c Channel) isSingle() bool {
	return c == Email || c == SMS || c == Push
}

func hasControlChar(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validateAddress(ch Channel, addr string) error {
	switch ch {
	case Email:
		parsed, err := mail.ParseAddress(addr)
		if err != nil || parsed.Name != "" || parsed.Address != addr {
			return ErrInvalidAddress
		}
		return nil
	case SMS:
		if !e164Pattern.MatchString(addr) {
			return ErrInvalidAddress
		}
		return nil
	case Push:
		if addr == "" {
			return ErrInvalidAddress
		}
		return nil
	default:
		return ErrChannelNotAllowed
	}
}

func newID() (ID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return ID(hex.EncodeToString(b[:])), nil
}

func (m *Messages) emailDomain(fromAddr string) string {
	domain := m.cfg.MessagesEmailDomain()
	if domain != "" {
		return domain
	}
	if at := strings.LastIndexByte(fromAddr, '@'); at >= 0 && at+1 < len(fromAddr) {
		return fromAddr[at+1:]
	}
	return "localhost"
}

func (m *Messages) notify(ch Channel) {
	if w, ok := m.wake[ch]; ok {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

// Send validates to and msg, renders msg in to.Locale, stores an ordinary message in bbolt (or queues
// a Secret message in memory), wakes the channel worker, and returns the assigned ID without waiting for delivery.
// It must not be called inside an open write transaction on the outbox's bbolt.DB.
func (m *Messages) Send(ctx context.Context, to Recipient, msg Message) (ID, error) {
	env, now, err := m.prepare(ctx, to, msg)
	if err != nil {
		return "", err
	}
	id := env.ID

	firstDue := now
	if msg.scheduledNotBefore().After(now) {
		firstDue = msg.scheduledNotBefore()
	}
	rec := Record{
		ID:       id,
		Kind:     env.Kind,
		Channel:  to.Channel,
		State:    Queued,
		Attempts: 0,
		Created:  now,
		Updated:  now,
		Subject:  msg.subjectTag(),
	}
	body := storedBody{
		Envelope:   env,
		FirstDueAt: firstDue,
		NextDueAt:  firstDue,
		NotAfter:   env.NotAfter,
	}

	if msg.isSecret() {
		m.mu.Lock()
		m.seq++
		m.secrets[id] = &memItem{
			Seq:    m.seq,
			Record: rec,
			Body:   body,
		}
		m.mu.Unlock()
		m.notify(to.Channel)
		return id, nil
	}

	recBytes, err := encodeRecord(rec)
	if err != nil {
		return "", err
	}
	bodyBytes, err := encodeBody(body)
	if err != nil {
		return "", err
	}

	err = m.db.Update(func(tx *bbolt.Tx) error {
		root := tx.Bucket(m.topBucket)
		if err := root.Bucket(recordsBucket).Put([]byte(id), recBytes); err != nil {
			return err
		}
		return root.Bucket(bodiesBucket).Put([]byte(id), bodyBytes)
	})
	if err != nil {
		return "", err
	}

	m.notify(to.Channel)
	return id, nil
}

// prepare checks to and msg, renders msg in to.Locale, and returns the envelope with its new ID, and the time it
// went by. Nothing is stored or sent.
func (m *Messages) prepare(ctx context.Context, to Recipient, msg Message) (Envelope, time.Time, error) {
	fail := func(err error) (Envelope, time.Time, error) { return Envelope{}, time.Time{}, err }
	if !to.Channel.isSingle() || msg.allowedChannels()&to.Channel == 0 {
		return fail(ErrChannelNotAllowed)
	}
	if tr, ok := m.transports[to.Channel]; !ok || tr == nil {
		return fail(ErrNoTransport)
	}

	tok := msg.kindIdentity()
	key := msg.kindKey()
	if tok == nil || key == "" {
		return fail(ErrChannelNotAllowed)
	}
	m.mu.Lock()
	if existing, ok := m.kinds[key]; ok && existing != tok {
		m.mu.Unlock()
		return fail(ErrDuplicateKind)
	} else if !ok {
		m.kinds[key] = tok
	}
	m.mu.Unlock()

	fromAddr := m.cfg.MessagesEmailFromAddress()
	fromName := m.cfg.MessagesEmailFromName()
	if hasControlChar(to.Address) || hasControlChar(to.Name) || hasControlChar(fromAddr) || hasControlChar(fromName) || hasControlChar(m.cfg.MessagesEmailDomain()) {
		return fail(ErrControlChar)
	}
	if err := validateAddress(to.Channel, to.Address); err != nil {
		return fail(err)
	}

	now := m.now()
	notBefore := msg.scheduledNotBefore()
	notAfter := msg.scheduledNotAfter()
	if err := checkSubject(msg.subjectTag()); err != nil {
		return fail(err)
	}
	if msg.isSecret() && notAfter.IsZero() {
		return fail(ErrMissingDeadline)
	}
	if !notAfter.IsZero() {
		if !notAfter.After(now) {
			return fail(ErrInvalidWindow)
		}
		if !notBefore.IsZero() && !notAfter.After(notBefore) {
			return fail(ErrInvalidWindow)
		}
	}

	rctx := ctx
	if m.tr != nil {
		rctx = i18n.WithContext(ctx, m.tr, m.tr.Match(to.Locale))
	}
	subject, text, htmlBody, data, err := msg.renderParts(rctx, to.Channel)
	if err != nil {
		return fail(err)
	}
	if hasControlChar(subject) {
		return fail(ErrControlChar)
	}

	size := len(subject) + len(text) + len(htmlBody)
	for dk, dv := range data {
		size += len(dk) + len(dv)
	}
	if size > m.cfg.MessagesMaxSize() {
		return fail(ErrTooLarge)
	}

	id, err := newID()
	if err != nil {
		return fail(err)
	}

	var (
		messageID string
		from      Sender
	)
	if to.Channel == Email {
		from = Sender{
			Address: fromAddr,
			Name:    fromName,
		}
		messageID = "<" + string(id) + "@" + m.emailDomain(fromAddr) + ">"
	}

	return Envelope{
		ID:        id,
		MessageID: messageID,
		Kind:      key,
		From:      from,
		To:        to,
		Subject:   subject,
		Text:      text,
		HTML:      htmlBody,
		Data:      data,
		NotAfter:  notAfter,
	}, now, nil
}

// Each calls Send for each recipient in recipients in order, returning all assigned IDs and errors.Join of any failures (ADR 0005).
func (m *Messages) Each(ctx context.Context, recipients []Recipient, msg Message) ([]ID, error) {
	ids := make([]ID, len(recipients))
	var errs []error
	for i, to := range recipients {
		id, err := m.Send(ctx, to, msg)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ids[i] = id
	}
	return ids, stderrors.Join(errs...)
}

// checkSubject refuses a WithSubject tag longer than MaxSubject bytes, or
// one that isn't valid, printable UTF-8 (it ends up in logs and on pages).
func checkSubject(s string) error {
	if len(s) > MaxSubject || !utf8.ValidString(s) {
		return ErrInvalidSubject
	}
	for _, r := range s {
		// IsPrint also rejects line and paragraph separators, bidi and
		// zero-width format characters and unassigned runes, which a log
		// line or an activity page would take as layout.
		if !unicode.IsPrint(r) {
			return ErrInvalidSubject
		}
	}
	return nil
}
