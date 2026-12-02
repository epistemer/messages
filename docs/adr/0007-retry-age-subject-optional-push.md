# ADR 0007: the retry age counts from the first attempt; a subject tag; optional Web Push keys

Status: accepted by epistemer on 2026-12-02 (neozp D13–D14). Interface
amendment A6. Confab findings F58, F60 and F77.

## F60: `retry.max_age`

**Before.** The age limit was measured from `max(Send, NotBefore)`
(ADR 0003). When the delivery loop wasn't running (an outage, a deploy
that took a day), every message that fell due meanwhile failed with
`retry_limit_exceeded` the moment the loop returned, after zero attempts. With
the default 24 hours, an outage longer than a day lost every message due in it.

**Now.** The age limit bounds *retries*. It counts from the first attempt
(`storedBody.FirstAttemptAt`, set when the first attempt is claimed) and
applies only once at least one attempt was made. The first attempt of a message
always runs, however late. Retries stop when the next retry would fall at or
past `first attempt + retry.max_age`, as before. `NotAfter` is the
deadline for a message that is useless late; `retry.attempts` is unchanged.

**Upgrade.** A body written before A6 has no first-attempt time. If it already
has attempts, its age counts from its first due time, as it did. No outbox
migration: the layout stays 1, and `first_attempt_at` is a new optional
protobuf field (an absent one reads as the zero time).

**Rejected.** Never failing an untried message but keeping the old origin for
retries (the audit's alternative): it keeps a second origin to document, and
for a message that was tried once long ago it behaves like this one.

## F58: `WithSubject`

An event leaves the address out on purpose, so an activity page can't say
whom a message was for. `Message.WithSubject(id)` sets an opaque tag (at most
128 bytes of printable UTF-8; `ErrInvalidSubject` otherwise) that `Send` stores
in the `Record` (protobuf field `subject`) and copies to every `Event`
(`Event.Subject`). It isn't the mail's subject line and isn't logged beyond
what `Record` already is. authmessages sets it to the user id of the
`auth.Message`.

## F77: optional Web Push keys

`messagesschema.WebPush()` no longer marks `vapid_public_key`,
`vapid_private_key` and `subscriber` required: every command that used the
group needed the pair, though only the one that sends push does, and cfgx's
one key tree per app means an app can't leave a group out for one command
(Confab's attempt: "seed uses group messages, which isn't passed to
dsl.App"). `webpush.New` refuses an empty key or subscriber, naming the keys
(`webpush: not configured, set messages.webpush.vapid_public_key, …`), so a
deployment that sends push fails when it starts.

## What counts as an attempt, and going back

- An attempt *starts* when the loop claims the message (`Record.Attempts`
  has always said "attempts started"). A claim that never reached the wire
  (a crash, or a shutdown between the claim and `Deliver`) still counts, and
  starts the age: the same bounded-crash-loop rule as the attempt count. A
  message in that state, found after a longer outage than the age, is stopped
  by `retry_limit_exceeded` instead of being tried once more. That is
  accepted: the alternative needs a durable "reached the wire" mark before
  every send, which the claim exists to avoid.
- There is no downgrade to v0.3.x with queued messages that carry a subject
  tag or have been tried: v0.3.0 reads the layout but rewrites its records
  without the new fields (the age then counts from the due time again, and
  the tag is lost). Copy `messages.db` before the first start on v0.4.0 if you
  might go back, as for v0.3.0.
- A stored record or body whose new fields can't be right (a tag that fails
  the rules, a `first_attempt_at` outside years 1-9999) is corrupt, as any
  value that doesn't fit its key is (`ReasonCorrupt`). The event of a record
  too damaged to decode has no `Subject`.

## Consequences

- messages v0.4.0, `messagesschema/v0.3.0`, `webpush/v0.2.0`,
  `authmessages/v0.2.0`.
- No exported name changes; the additions are `WithSubject`, `MaxSubject`,
  `ErrInvalidSubject`, `Record.Subject` and `Event.Subject`.
- A behaviour change for apps that relied on an old message failing at once
  after an outage: none known.
