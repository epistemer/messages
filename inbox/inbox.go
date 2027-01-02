// Package inbox keeps notices where their receiver can read them again inside
// the app: listed newest first, counted while unread, and marked when read
// (amendment A8, ADR 0008).
//
// A notice is put in the app's PostgreSQL database in the transaction of the
// event that causes it, so an event that rolls back leaves no notice behind.
// It is stored as its kind's key and its data, not as text: it is rendered
// when it is listed, with the context of whoever lists it, so a reader sees
// it in the language they read the app in, even after they change it.
//
// Declare a kind at package level, as with messages.Declare:
//
//	var (
//		L10nShippedTitle = i18n.Key("shop.order_shipped.title", "Order %s has shipped")
//
//		OrderShipped = inbox.Declare(inbox.Spec[string]{
//			Key:   "shop.order_shipped",
//			Title: func(ctx context.Context, id string) string { return L10nShippedTitle.T(ctx, id) },
//		})
//	)
//
//	box := inbox.New()
//	id, err := box.Put(ctx, tx, inbox.Receiver{Type: "customer", ID: "42"}, OrderShipped.With("ORD-42"))
//
// A kind may also go out on other channels (Spec.Also): Relay hands those to
// the app, which sends them with messages.Send, after the transaction that
// put the notice commits.
//
// The table is the app's: Schema is the SQL for one of its migrations.
package inbox

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/epistemer/messages"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Schema creates the table inbox and its indexes. An app copies it into a
// migration of its own; the package runs no DDL.
//
//go:embed schema.sql
var Schema string

// Receiver is whom a notice is for: a type the app chooses, such as
// "customer", and an id. Ids are text, so an app with bigint ids and one with
// string ids share the table. Neither may be empty, longer than 200 bytes,
// or hold a control character.
type Receiver struct {
	Type string
	ID   string
}

// Spec declares a kind of notice whose data is D. D is stored as JSON, so it
// must survive encoding/json; keep it to what the texts need, such as ids,
// amounts and names.
type Spec[D any] struct {
	Key   string                                // Permanent identifier, unique across the app. Required.
	Title func(ctx context.Context, d D) string // The notice's title in the reader's language. Required.
	Text  func(ctx context.Context, d D) string // Its body. Optional.
	Link  func(ctx context.Context, d D) string // Where it leads in the app, such as "/orders/42". Optional.

	// Also, when set, sends the notice on Channels too, as the message it
	// returns, once the transaction that put it commits (see Box.Relay).
	// Channels must be set with Also and only with it.
	Also     func(d D) messages.Message
	Channels messages.Channel
}

// Kind is a declared kind of notice.
type Kind[D any] struct {
	spec Spec[D]
}

// kind is a Kind with its data type erased, for rendering stored notices.
type kind interface {
	render(ctx context.Context, data []byte) (title, text, link string, err error)
	also(data []byte) (messages.Message, error)
}

var (
	kindsMu sync.RWMutex
	kinds   = map[string]kind{}
)

const anyChannel = messages.Email | messages.SMS | messages.Push

// Declare validates spec and returns its Kind. It panics if Key is empty or
// already declared, Title is nil, Also is set without Channels or Channels
// without Also, or Channels holds a bit other than Email, SMS and Push.
func Declare[D any](spec Spec[D]) *Kind[D] {
	switch {
	case !name(spec.Key):
		panic(fmt.Sprintf("inbox: Declare with invalid Key %q", spec.Key))
	case spec.Title == nil:
		panic("inbox: Declare " + spec.Key + " without Title")
	case (spec.Also == nil) != (spec.Channels == 0):
		panic("inbox: Declare " + spec.Key + " needs Also and Channels together")
	case spec.Channels&^anyChannel != 0:
		panic("inbox: Declare " + spec.Key + " with invalid Channels")
	}
	k := &Kind[D]{spec: spec}
	kindsMu.Lock()
	defer kindsMu.Unlock()
	if _, ok := kinds[spec.Key]; ok {
		panic("inbox: Declare " + spec.Key + " twice")
	}
	kinds[spec.Key] = k
	return k
}

// Key returns the kind's permanent key.
func (k *Kind[D]) Key() string { return k.spec.Key }

// With binds d to the kind and returns a Notice for Box.Put.
func (k *Kind[D]) With(d D) Notice {
	data, err := json.Marshal(d)
	if err != nil {
		err = fmt.Errorf("inbox: encode %s: %w", k.spec.Key, err)
	}
	return Notice{key: k.spec.Key, data: data, relay: k.spec.Channels, err: err}
}

func (k *Kind[D]) decode(data []byte) (D, error) {
	var d D
	if err := json.Unmarshal(data, &d); err != nil {
		return d, fmt.Errorf("inbox: decode %s: %w", k.spec.Key, err)
	}
	return d, nil
}

func (k *Kind[D]) render(ctx context.Context, data []byte) (title, text, link string, err error) {
	d, err := k.decode(data)
	if err != nil {
		return "", "", "", err
	}
	title = k.spec.Title(ctx, d)
	if k.spec.Text != nil {
		text = k.spec.Text(ctx, d)
	}
	if k.spec.Link != nil {
		link = k.spec.Link(ctx, d)
	}
	return title, text, link, nil
}

func (k *Kind[D]) also(data []byte) (messages.Message, error) {
	if k.spec.Also == nil {
		return messages.Message{}, fmt.Errorf("inbox: %s sends on no other channel", k.spec.Key)
	}
	d, err := k.decode(data)
	if err != nil {
		return messages.Message{}, err
	}
	return k.spec.Also(d), nil
}

func lookup(key string) (kind, bool) {
	kindsMu.RLock()
	defer kindsMu.RUnlock()
	k, ok := kinds[key]
	return k, ok
}

// Notice is a kind bound to its data, ready for Box.Put.
type Notice struct {
	key   string
	data  []byte
	relay messages.Channel
	err   error
}

// Entry is a stored notice, rendered for whoever listed it.
type Entry struct {
	ID     int64
	Kind   string    // The kind's key.
	Title  string    // Rendered with the lister's context.
	Text   string    // Empty when the kind has no Text.
	Link   string    // Empty when the kind has no Link.
	At     time.Time // When it was put.
	ReadAt time.Time // Zero while unread.

	// Err is set, and Title, Text and Link are empty, when the notice can't
	// be rendered: its kind is no longer declared (ErrUnknownKind), its data
	// no longer fits the kind's type, or one of the kind's functions panics.
	// The rest of the list is unharmed.
	Err error
}

// Read reports whether the notice was marked read.
func (e Entry) Read() bool { return !e.ReadAt.IsZero() }

var (
	// ErrReceiver is returned for a receiver with an empty, overlong or
	// control-character type or id.
	ErrReceiver = errors.New("inbox: invalid receiver")
	// ErrNotice is returned by Put for a Notice not made by Kind.With.
	ErrNotice = errors.New("inbox: notice not made by Kind.With")
	// ErrNotFound is returned by MarkRead when the receiver has no such notice.
	ErrNotFound = errors.New("inbox: no such notice")
	// ErrUnknownKind is set on an Entry, or returned by Relay, for a stored
	// notice whose kind isn't declared in this program.
	ErrUnknownKind = errors.New("inbox: unknown kind")
)

// Querier runs statements: a pgx.Tx, a *pgx.Conn or a *pgxpool.Pool.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Beginner starts transactions: a *pgx.Conn or a *pgxpool.Pool.
type Beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Option configures a Box.
type Option func(*Box)

// WithClock sets where the Box reads the time it stamps on a notice and on
// marking it read. The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(b *Box) { b.now = now }
}

// WithLogger sets where the Box logs a kind of notice that panics: its key,
// the notice's id and the stack, once for each place where the kind is
// called, and not what the panic said, which may be the notice. The default
// is slog.Default().
func WithLogger(l *slog.Logger) Option {
	return func(b *Box) {
		if l != nil {
			b.log = l
		}
	}
}

// Box reads and writes the inbox table.
type Box struct {
	now func() time.Time
	log *slog.Logger

	mu      sync.Mutex
	relayed int64          // the last notice Relay looked at: the next call goes on after it
	logged  map[fault]bool // the faults that are in the log already
}

// fault is where a kind of notice panicked.
type fault struct {
	kind string
	in   place
}

// place is what was called when a notice panicked.
type place string

const (
	inTexts place = "Title, Text or Link"
	inAlso  place = "Also"
	inSend  place = "Send" // the app's function, with the message's own texts
)

// try calls f, which calls functions of the app's for a notice, and returns a
// panic in it as an error of that notice alone. An app's own words in a panic
// may hold the notice, so only those of the Go runtime, such as an index out
// of range, are quoted; of any other its type is named.
func (b *Box) try(key string, id int64, in place, f func() error) (err error) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		what := fmt.Sprintf("%T", p)
		if e, ok := p.(runtime.Error); ok {
			what = e.Error()
		}
		err = fmt.Errorf("inbox: %s panicked in %s: %s", key, in, what)

		b.mu.Lock()
		at := fault{kind: key, in: in}
		said := b.logged[at]
		if !said {
			if b.logged == nil {
				b.logged = map[fault]bool{}
			}
			b.logged[at] = true // once: a notice that always panics does so at every Relay
		}
		b.mu.Unlock()
		if !said {
			b.log.Error("inbox: a notice panicked", "kind", key, "notice", id, "in", string(in), "panic", what, "stack", string(debug.Stack()))
		}
	}()
	return f()
}

// New returns a Box.
func New(opts ...Option) *Box {
	b := &Box{now: time.Now, log: slog.Default()}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Put stores n for to in the caller's transaction, so it commits or rolls
// back with the event that causes it, and returns its id. A kind with Also
// is left for Relay.
func (b *Box) Put(ctx context.Context, tx pgx.Tx, to Receiver, n Notice) (int64, error) {
	if !receiver(to) {
		return 0, ErrReceiver
	}
	if n.key == "" {
		return 0, ErrNotice
	}
	if n.err != nil {
		return 0, n.err
	}
	var id int64
	err := tx.QueryRow(ctx, `insert into inbox (receiver_type, receiver_id, kind, data, relay, at)
		values ($1, $2, $3, $4, $5, $6) returning id`,
		to.Type, to.ID, n.key, string(n.data), int(n.relay), b.now()).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("inbox: put: %w", err)
	}
	return id, nil
}

// DefaultLimit is the page size List and ListUnread use for a limit of zero
// or less, and MaxLimit the largest page they return: a larger limit is cut
// to it.
const (
	DefaultLimit = 50
	MaxLimit     = 500
)

// List returns to's notices newest first, rendered with ctx, so with the
// lister's language. It starts after the notice with id before, or at the
// newest when before is zero or less: pass the last Entry's ID for the next
// page.
func (b *Box) List(ctx context.Context, q Querier, to Receiver, before int64, limit int) ([]Entry, error) {
	return b.list(ctx, q, to, before, limit, "")
}

// ListUnread is List with only the notices not marked read. A page is full
// while enough unread notices are left, however many read ones lie between
// them, and marking notices read between two pages, the last Entry's too,
// neither repeats nor skips another.
func (b *Box) ListUnread(ctx context.Context, q Querier, to Receiver, before int64, limit int) ([]Entry, error) {
	return b.list(ctx, q, to, before, limit, " and read_at is null")
}

// list is List and ListUnread. where is SQL that narrows the receiver's
// notices: "" for all of them, or a constant that starts with " and ". It is
// text in the query and not a parameter, so that a partial index can serve
// it.
func (b *Box) list(ctx context.Context, q Querier, to Receiver, before int64, limit int, where string) ([]Entry, error) {
	if !receiver(to) {
		return nil, ErrReceiver
	}
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	upto := int64(math.MaxInt64) // the newest, whatever its id
	if before > 0 {
		upto = before - 1
	}
	// $3 is compared with id and nothing else, so PostgreSQL types it bigint
	// like id: beside a literal, as in $3 <= 0, it would be an integer and
	// refuse ids past 2^31-1.
	rows, err := q.Query(ctx, `select id, kind, data::text, at, read_at from inbox
		where receiver_type = $1 and receiver_id = $2 and id <= $3`+where+`
		order by id desc limit $4`, to.Type, to.ID, upto, limit)
	if err != nil {
		return nil, fmt.Errorf("inbox: list: %w", err)
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var e Entry
		var data string
		var readAt *time.Time
		if err := rows.Scan(&e.ID, &e.Kind, &data, &e.At, &readAt); err != nil {
			return nil, fmt.Errorf("inbox: list: %w", err)
		}
		if readAt != nil {
			e.ReadAt = *readAt
		}
		if k, ok := lookup(e.Kind); !ok {
			e.Err = fmt.Errorf("%w: %s", ErrUnknownKind, e.Kind)
		} else {
			e.Err = b.try(e.Kind, e.ID, inTexts, func() (err error) {
				e.Title, e.Text, e.Link, err = k.render(ctx, []byte(data))
				return err
			})
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("inbox: list: %w", err)
	}
	return out, nil
}

// Unread counts to's notices that aren't marked read.
func (b *Box) Unread(ctx context.Context, q Querier, to Receiver) (int, error) {
	if !receiver(to) {
		return 0, ErrReceiver
	}
	var n int
	err := q.QueryRow(ctx, `select count(*) from inbox
		where receiver_type = $1 and receiver_id = $2 and read_at is null`, to.Type, to.ID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("inbox: unread: %w", err)
	}
	return n, nil
}

// MarkRead marks one of to's notices read. Marking it again keeps the first
// time. It returns ErrNotFound when to has no notice with that id, so one
// receiver can't mark another's.
func (b *Box) MarkRead(ctx context.Context, q Querier, to Receiver, id int64) error {
	if !receiver(to) {
		return ErrReceiver
	}
	tag, err := q.Exec(ctx, `update inbox set read_at = coalesce(read_at, $4)
		where id = $1 and receiver_type = $2 and receiver_id = $3`, id, to.Type, to.ID, b.now())
	if err != nil {
		return fmt.Errorf("inbox: mark read: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkAllRead marks every unread notice of to read and returns how many.
func (b *Box) MarkAllRead(ctx context.Context, q Querier, to Receiver) (int64, error) {
	if !receiver(to) {
		return 0, ErrReceiver
	}
	tag, err := q.Exec(ctx, `update inbox set read_at = $3
		where receiver_type = $1 and receiver_id = $2 and read_at is null`, to.Type, to.ID, b.now())
	if err != nil {
		return 0, fmt.Errorf("inbox: mark all read: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Erase deletes every notice of to, relayed or not, and returns how many:
// for when the app forgets a receiver.
func (b *Box) Erase(ctx context.Context, q Querier, to Receiver) (int64, error) {
	if !receiver(to) {
		return 0, ErrReceiver
	}
	tag, err := q.Exec(ctx, `delete from inbox where receiver_type = $1 and receiver_id = $2`, to.Type, to.ID)
	if err != nil {
		return 0, fmt.Errorf("inbox: erase: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Send delivers a notice's message on one channel, usually by looking up to's
// address for ch and calling messages.Send. Returning nil marks the channel
// relayed.
type Send func(ctx context.Context, to Receiver, ch messages.Channel, m messages.Message) error

// Relay hands committed notices whose kind has Also to send, once for each of
// their channels, and returns how many channels it relayed. It looks at no
// more than limit notices (DefaultLimit for zero or less), in id order,
// starting after the last notice the Box's previous Relay call looked at and
// going round to the oldest again, so notices that keep failing never keep
// newer ones waiting. Keep one Box for the process, since the Box remembers
// where to go on.
//
// Each notice is relayed in a transaction of its own, which locks its row, so
// two Relay calls never hand over the same notice at once. A channel is
// marked relayed when send returns nil; if the process stops between the two,
// that channel is handed over again: at least once. A channel whose send
// fails stays for a later call; Relay goes on with the others and returns
// the errors joined. A panic in a kind's Also, in its message's texts or in
// send is such an error, so it costs its own notice and no other.
func (b *Box) Relay(ctx context.Context, db Beginner, limit int, send Send) (int, error) {
	if limit <= 0 {
		limit = DefaultLimit
	}
	b.mu.Lock()
	start := b.relayed
	b.mu.Unlock()
	var (
		relayed int
		errs    []error
		last    = start
		upto    int64 // 0: no bound; once round to the oldest, the start
	)
	for range limit {
		n, id, err := b.relayOne(ctx, db, last, upto, send)
		if id == 0 {
			if err != nil {
				errs = append(errs, err)
				break
			}
			if upto != 0 || start == 0 {
				break // looked at every notice once
			}
			last, upto = 0, start // round to the oldest
			n, id, err = b.relayOne(ctx, db, last, upto, send)
			if id == 0 {
				if err != nil {
					errs = append(errs, err)
				}
				break
			}
		}
		last = id
		relayed += n
		if err != nil {
			errs = append(errs, err)
		}
	}
	b.mu.Lock()
	b.relayed = last
	b.mu.Unlock()
	return relayed, errors.Join(errs...)
}

// relayOne relays the oldest notice after last, and no later than upto when
// upto isn't zero, that has channels left. It returns the notice's id, or
// zero when there is none or it failed before finding one.
func (b *Box) relayOne(ctx context.Context, db Beginner, last, upto int64, send Send) (n int, id int64, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("inbox: relay: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	var (
		to      Receiver
		key     string
		data    string
		pending int
	)
	err = tx.QueryRow(ctx, `select id, receiver_type, receiver_id, kind, data::text, relay from inbox
		where relay <> 0 and id > $1 and ($2::bigint = 0 or id <= $2) order by id limit 1 for update skip locked`, last, upto).
		Scan(&id, &to.Type, &to.ID, &key, &data, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("inbox: relay: %w", err)
	}
	k, ok := lookup(key)
	if !ok {
		return 0, id, fmt.Errorf("%w: %s (notice %d)", ErrUnknownKind, key, id)
	}
	var msg messages.Message
	err = b.try(key, id, inAlso, func() (err error) {
		msg, err = k.also([]byte(data))
		return err
	})
	if err != nil {
		return 0, id, fmt.Errorf("inbox: relay notice %d: %w", id, err)
	}
	left := messages.Channel(pending)
	var errs []error
	for _, ch := range []messages.Channel{messages.Email, messages.SMS, messages.Push} {
		if left&ch == 0 {
			continue
		}
		if err := b.try(key, id, inSend, func() error { return send(ctx, to, ch, msg) }); err != nil {
			errs = append(errs, fmt.Errorf("inbox: relay notice %d by %s: %w", id, ch, err))
			continue
		}
		left &^= ch
		n++
	}
	if n > 0 {
		if _, err := tx.Exec(ctx, `update inbox set relay = $2 where id = $1`, id, int(left)); err != nil {
			return 0, id, fmt.Errorf("inbox: relay: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return 0, id, fmt.Errorf("inbox: relay: %w", err)
		}
	}
	return n, id, errors.Join(errs...)
}

const maxName = 200

func receiver(r Receiver) bool { return name(r.Type) && name(r.ID) }

// name is non-empty UTF-8 of at most 200 bytes with no control character.
func name(s string) bool {
	return s != "" && len(s) <= maxName && utf8.ValidString(s) &&
		!strings.ContainsFunc(s, unicode.IsControl)
}
