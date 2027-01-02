# Status

## 2027-01-02: `messages/fcm`, points that were left for v0.1.1

- **Which refusal means a dead address:** the words "registration token" were looked for in
  the 200 bytes of Firebase's text that go in the error, and under any status. A refusal
  that says it later was `Permanent`, so the app kept the address; one that isn't a 400 would
  have cost an app a good address.
  - *How it got in:* the text was cut before it was read, and the status was asked about
    for everything but the address.
  - *Why nothing caught it:* each refusal in the tests was short and had the status that
    Firebase documents. `TestWhatEachRefusalIs` has a long one and two of other statuses now.
- **Waiting for an access token:** one message held a lock while it asked Google, so that
  many would ask once. Whoever waited for the lock couldn't leave when its own context
  ended, and a first one that gave up had the next ask again.
  - *How it got in:* a mutex knows no context, and "ask once" was the only thing wanted of it.
  - *Why nothing caught it:* the test of many messages at once has a Google that answers
    at once. `TestWhoeverWaitsForAnAccessTokenMayLeave` has one that doesn't.
  - Now the request runs by itself for 10 seconds at most. It is the package's first
    goroutine of its own, so a client that panics there is an error and not the program's end.
- **A replaced key:** the next message reads the new key and fails with `ErrKey` if it is no
  key, and it always did: nothing was sent with the old one. But the old key and its access
  token stayed in memory until a good key came. Both go at once now, and a token that
  was being fetched for the old key isn't kept.
  - *How it got in:* the new key was parsed before the old one was let go.
  - *Why nothing caught it:* the tests looked at what was sent, and not at what is held.
  - A store that can't be read at the moment is not a replacement: the key stays in memory
    for when it can, and messages wait.
- **Tests:** the one that no error shows the key looked for `PRIVATE` in errors about a value
  without it. `TestAnErrorNeverShowsTheKey` breaks a whole key file in seven ways. One more
  replaces the key four times while eight senders run, under the race detector.
- **Looked for the same in `webpush`:** its keys are read once, at the start, and it waits for
  nothing that is shared.
- **Next:** the other family's review, the merge, then the tag `fcm/v0.1.1`.

## 2027-01-02: `Erase`, for an app that forgets somebody (A13, proposed)

- **Asked for:** the address that a message went to was thought to stay for `retention` after
  it was sent, also when its person is erased meanwhile.
- **Looked up first, and it isn't so:** the address is in the stored body, which goes in the
  transaction that ends the message. The record that stays has no address and never had.
  `TestWhatAnEndedMessageLeaves` reads every stored value for it. What does stay is the
  `WithSubject` tag, with the kind and the times; and a message that still waits is stored
  whole, address and text, and would be sent to somebody who is erased.
- **Landed:** `Erase(ctx, subject)` for both.
- **Decided for you (defaults):**
  - By subject and not by address. An address would find only what waits, and the same person
    has several. So an app tags what it sends, and a tag says what kind of id it is
    (`customer:42`): one that customers and staff could share would erase both.
  - The `Recorder` hears nothing. A `Cancelled` event for each waiting message would have
    an app write about the person whom it has just erased.
  - No index: it reads all records, in batches of 500, because it runs seldom and a record
    lives a week.
- **Not done:** bbolt can't wipe its free pages, so the bytes stay in the file until they are
  written over. `Compact` leaves them behind, as the guide says.
- **Waiting on you:** the lock of A13 before the release.

## 2027-01-02: why a message wasn't sent (A12, proposed)

- **Asked for:** an app that looks a message up with `Record` saw `Failed` and no more, so it
  asked again for an address that the provider refuses for good, as for a provider that was away.
- **Landed:** `Record.Reason`. The reason was known where the message ends and went to the
  `Recorder` alone; now it is stored beside the state in the same transaction.
- **Decided for you (defaults):**
  - The four values that `Event.Reason` has, and no others: `Expired`, `Cancelled` and `Lost`
    are states and say it by themselves, and `Attempts` says whether an expired message was tried.
  - The constants have no type, so they fit both fields. Giving `Event.Reason` the type `Reason`
    too would be neater, and would break a program that passes it on as a string.
  - What the provider wrote is never stored, because it may hold the address.
- **Files:** the layout stays 1. v0.6.1 opened a file with reasons in it and sent from it.
- **Waiting on you:** the lock of A12 before the release.

## 2027-01-02: a transport that panics

- **What:** a panic in `Transport.Deliver` on the loop's goroutine ended the program. The message
  had its attempt counted before, so the next start tried it again and ended too, until its
  attempts were used up. Every other message waited for that.
- **Now:** it is a fault of that one message. It is logged with its stack, and retried with
  the usual wait and limits. What the panic said isn't logged, only its type, unless the
  Go runtime says it: an app's own words may hold the message or the address (interface 2, item 4).
- **A `Recorder`** was recovered already, and silently: an app whose recorder failed each
  time had nothing that said so. It is logged now.
- *How it got in:* the loop was written for transports that return errors, and the one
  `recover` in it was for the other callback, from a review.
- *Why nothing caught it:* no test had a transport that panics, and the recorder's asked only
  that `Flush` goes on. `TestATransportThatPanics`, `TestRunOutlivesATransportThatPanics` and
  `TestARecorderThatPanicsIsLogged` do now.
- **Looked for the same elsewhere:** texts are rendered in `Send`, and `Deliver` calls the
  transport, on the caller's goroutine, so a panic there stays the caller's, as `jobs` and
  `net/http` expect. `messages/inbox` has the same fault in `Relay`, fixed by itself.

## 2027-01-02: a notice that panics (A14, proposed)

- **What:** one stored notice whose text or `Also` panics on its data ended the program at the
  next `Relay`, and again after each start, because the notice was still there. None
  behind it went out. In `List` it failed its reader's whole page.
- **Now:** it is an error of that one notice, where one whose data no longer decodes had been
  handled from the start. It is tried once a round, as any notice that fails, since a
  release may mend it. The error that each `Relay` returns is one short line, and the stack
  is logged once for each kind and place.
- *How it got in:* a kind's functions were taken to fail only by what they return, and they
  return no error. That they run on what an older version stored was thought of for the
  decoding alone.
- *Why nothing caught it:* no test's kind panicked. Three do now, in each function of a kind,
  in the message's own texts, and in `send`.
- **Decided for you (defaults):** no wait that grows with each failure, and no end to the
  tries. That needs a column in an app's table, and one row read each round costs little.
- **Looked for the same in the root:** its loop has it too, with a transport, fixed by itself.
- **Waiting on you:** the lock of A14 (`inbox.WithLogger`) before the release.

## 2026-12-27: the review of `Deliver` (A10)

- **Reviewed** by Gemini Neon (High): nothing held the release of v0.6.0, and four
  points were left for later. Three are true and fixed, each with a test that
  failed before. No message was lost or sent twice by them.
- **The fourth was no fault:** the skill's example passed a wait of zero to
  `jobs.RetryAfter`, which takes the later of the wait and its own backoff. #33 made
  it `wait > 0` all the same, as in the guide.
- **How they got in:** `Deliver` judged both ends of the window before rendering, and
  a template may take a while. Why nothing caught it: every message in the tests
  rendered at once. One now takes a minute.
- **Next:** the other family's look, the merge, then a patch release of each.

## 2026-12-27: `authmessages` on v0.6.0

- **Landed:** `v0.6.0` is tagged, so `authmessages/go.mod` names it instead of a
  branch's commit. The skill's job asks `wait > 0`, as the guide does: a transport may
  say "again" with no time.
- **A test failed by chance:** `TestDeliverReturnsTheAnswer` looked for `550` in the
  log, to see that the transport's words aren't there, and a message's random ID had
  those digits (about 3 runs in 100). It looks for the words now. A test that wants
  something absent has to name what no random part can hold.
- **Next:** the merge, then the tag `authmessages/v0.3.0`.

## 2026-12-26: `Deliver`, for a caller that must know (A10)

- **Asked by you:** mails are asynchronous work for jobs, and the record in the
  database has to show when one never went. You locked `Deliver` the same day.
- **Landed** (pull request, not merged): `Messages.Deliver`. `Send`'s checks and
  rendering moved into one function that both call; what `Send` does is unchanged.
- **Decided for you (defaults):**
  - A message refused before it is sent comes back `Permanent` when repeating it
    changes nothing, so a job stops at once.
  - No record and no Event: the caller has the answer, and two answers could
    disagree.
- **Locked by you too, the same day:** `authmessages.WithDeliver()`, off by
  default. Without it a job can't send auth's own messages, such as a recovery
  link, and learn how it went. Sign-in and recovery pages must never use it.
- **Next:** the review by the other model family, the merge, the tag `v0.6.0`; then
  `authmessages/go.mod` moves from this branch's commit to it, and
  `authmessages/v0.3.0` is tagged.
- **Waiting on you:** nothing.

## 2026-12-22: no Arabic written in the repository

- **Asked by you:** no Arabic letter in the code, and the English written
  beside one goes with it (2026-12-22).
- **Landed:** 124 lines. Tests take their text in Arabic letters from
  `testtext`, which makes it from another text and keeps the formatting verbs.
  authmessages' tests had a list of 17 translations and, beside every English
  text, the Arabic one; now each key is translated from its own text, and the
  wanted Arabic comes from the wanted English. `authmessages` and the two
  spikes are modules of their own, so each has its copy of `testtext`.
- **How it got in:** each test that needed a second language wrote some by
  hand, and nothing looked for it. neozp's `tools/agents/check` has that
  check now.
- No change to the exported API.

## 2026-11-24

- epistemer created the repository and delegated ownership until
  `v1.0.0` on the terms of the other neozp packages
  ([ownership.md](ownership.md)).
- Wrote [brief.md](brief.md) from Confab's outbox, auth's `Sender` and
  what an app that sends email, SMS and push needs.
- Review 0001 (Gemini 4 Neon (High); Argon was cooling down): 17 findings,
  all answered. The main changes: secret messages never touch disk, the
  outbox has its own bbolt file, small configs per transport,
  `Undeliverable` apart from `Permanent`, and `Spec[D]` with `Channels`.
- Next: epistemer's answers to the brief's open questions (§11, M0.3), then
  spikes S1–S3.

## 2026-11-29

- epistemer answered §11 (M0.3): the defaults for Q1–Q6 and Q8, and **yes to
  Q7**: push is in v0.1. D3 and §10 changed; spike S4 (push) joins S1–S3
  and must be recorded before the interface is locked.
- Next: spikes S1–S4.
- S1 (SMTP, ADR 0002): the standard library wins; both options need our own
  control-byte and cleartext guards. S2 (the outbox, ADR 0003): crash and
  at-least-once confirmed, secrets never reach the file; ordinary bodies
  stay in freed pages until reuse, so §5.3 now says deletion is logical.
  Run by Gemini 4 Argon (Medium) in worktrees outside the repo; I reviewed
  the ADRs and re-ran the tests (S1's needs Mailpit and skips without it).
- Next: S3 (auth in Confab) and S4 (push).
- S3 (auth in Confab, ADR 0004; Gemini 4 Argon (Medium) built it): all eight
  kinds fit. The brief's §9 changed: nil links allowed, `WithLocale` and
  `WithTitle` options, locale falls back to the request's. `Send` renders
  `Subject` and `HTML` only for email.
- S4 (push, ADR 0005): `Push` is a channel of the same model, one device per
  `Send`, a gone token is `Undeliverable`, Web Push (VAPID) ships as a nested
  module. The provider lookup is unchecked against the providers' pages.
- Open for epistemer (API design, in auth): F3 of ADR 0004 asks auth to add
  `Label` and `Client` to `auth.Message`, so notices can say which device or
  factor. Meanwhile the default notices stay generic.
- Next: M0.5, `docs/interface.md`, with a cross-model review, for epistemer
  to lock.

- M0.5: `docs/interface.md` drafted by Gemini 4 Argon (Medium) from the brief
  and ADRs 0002–0005; Claude read it as the cross-family review. It ends with
  eight `DECISION NEEDED` points, each with a default (§11), for epistemer.

- epistemer locked `docs/interface.md` (M0.5) with the defaults of its eight
  open points. M0 is done. Next: plan M1 onwards in the roadmap and build the
  core.

- M1, M2, smtp and webpush merged (PRs 5–8); dir, wire, messagestest, messagesschema and authmessages in PR 9. ADR 0005 now records the RFC check. Next: README, the `messages` skill, the v0.1.0 tag.

- v0.1.0 released 2026-11-29: `v0.1.0`, `webpush/v0.1.0`, `messagesschema/v0.1.0`, `authmessages/v0.1.0`. M1–M6 are built by Gemini 4 Argon (and Flash for messagestest) and reviewed by Claude; CI is green on three platforms. Interface amendments A1–A3 record built behaviour. Next: Confab replaces its outbox with `authmessages` and `dir`, which closes that part of neozp I1.

- v0.2.0 released 2026-11-29 (`v0.2.0`, `messagesschema/v0.2.0`; webpush and authmessages stay v0.1.0): amendment A4, epistemer's defaults for Confab F38–F41, with F43 fixed in the guide. Confab runs on it (example#6). Open: F42 (authmessages ships English only).

- P1 ([ADR 0006](adr/0006-protobuf-records.md), amendment A5, PR #17): the outbox stores protobuf records, as epistemer's rule for binary serialization asks. neozp's progress report of 2026-11-29 (§5.4) found the JSON.
  - `New` upgrades a v0.1 or v0.2 outbox in place, in one transaction. This is tested against bytes v0.2.0 wrote, one message in each state. `New` refuses a newer layout.
  - Times are `Timestamp`, since an app's deadline can be in 9999. `Data` keeps nil apart from empty.
  - No exported signature changes.
  - Review [0002](reviews/0002-protobuf-records.md) ran on GPT-OSS 120B (Medium), because every Gemini model was quota-exhausted. None of its nine findings led to a change.
  - Next: tag v0.3.0 and move Confab onto it. cfgx's store also writes JSON; that goes on the board as a follow-up for cfgx.

- v0.3.0 released 2026-11-29 (root module only; `webpush/v0.1.0`, `messagesschema/v0.2.0` and `authmessages/v0.1.0` work with it unchanged): P1, the outbox's protobuf records. Confab runs on it (epistemer/example#9). Its first start upgrades a v0.2 `messages.db` in place, checked end to end through Confab's `openMessages`. proxy.golang.org cached a failed fetch of the new tag for about 30 minutes; it serves v0.3.0 since.

## 2026-12-02

- Amendment A6 ([ADR 0007](adr/0007-retry-age-subject-optional-push.md)), from epistemer's answers to Confab F58, F60 and F77 (neozp D13–D14):
  - `Message.WithSubject`, with `Record.Subject` and `Event.Subject` (F58); authmessages sets it to the user id.
  - `retry.max_age` counts from the first attempt and never fails an untried message (F60). A message that fell due during an outage is now delivered when the loop returns.
  - The Web Push keys are optional in `messagesschema`, and `webpush.New` refuses a missing one by name (F77).
  - Not here: F42 waits for genx (module-shipped producers), and F64 (`Once`) is left to jobs.
- Waiting on you: nothing.
- v0.4.0 released 2026-12-02 with `webpush/v0.2.0`, `messagesschema/v0.3.0` and `authmessages/v0.2.0` (the nested modules require the new root and were tagged after it): A6 and ADR 0007. Review [0003](reviews/0003-a6.md) (Gemini 4 Carbon (High)): five fixes, two answered in ADR 0007. Confab moves onto it next (neozp board: F58, F60, F77 done).

## 2026-12-05

- epistemer answered the Confab fork's Decision on the dev mail files: `messages/dir` also writes a decoded `<id>.txt` for an Email (neozp D16). Amendment A7, v0.5.0; only the root changes, the nested modules stay at their tags.
  - The cause was in Confab's hand test, not in a flow: a token copied from the raw `.eml` carries `3D` and soft line breaks. A test pins that the `.eml` does not hold the link intact, so the day the encoding changes the test says the `.txt` is no longer needed.
  - The `.txt` is written from the envelope's own text after the `.eml`; a crash between the two re-delivers and rewrites both.
  - Waiting on you: nothing.

## 2026-12-11

- Amendment A8 ([ADR 0008](adr/0008-inbox.md)), for epistemer/neozp#27: a nested module, `messages/inbox`, keeps notices in the app's PostgreSQL.
  - Additive, so the package's call under neozp D19; epistemer can overturn any part.
  - A notice is put in the event's transaction and stored as kind and data, then rendered when listed, in the lister's language.
  - `Relay` sends a kind's other channels after commit through `messages.Send`, at least once, a failed channel kept for the next call.
  - Each rule's test was checked by breaking the code that keeps it: without `skip locked` two relays hand a channel over twice; without `coalesce` a second mark moves the read time; without the receiver in `MarkRead` one receiver marks another's; without clearing a channel it is sent again.
  - Requires the released `messages v0.5.0`, so no replace. Next: tag `inbox/v0.1.0` (a tag push, from epistemer's local session), then an app moves its inbox onto it.
- Review: no cross-family review yet; Gemini (agy) can't be reached from this cloud session.

## 2026-12-12

- Released `inbox/v0.1.0` (tag on the merge of #21). An app's inbox runs on it, so P4 is done.
  - Waiting on you: nothing. A cross-family review of the inbox is still owed.

## 2026-12-14

- Cross-family review of the inbox (Gemini via agy, checked by Claude) found that `Relay` started at the oldest notice on every call and counted failed notices toward its limit, so 50 notices whose send always fails blocked every newer one for good.
  - Fixed for `inbox/v0.1.1`, test first: the `Box` remembers the last notice a call looked at, the next call goes on after it and goes round to the oldest again. No schema or API change.
  - Decided for epistemer, overturnable: a round-robin cursor kept in the `Box`, rather than a retry time per notice (a schema change). A process that makes a new `Box` per call keeps the old behaviour, so the docs say to keep one.
  - Not changed (minor, from reading): list paging can skip a late commit; unknown relay bits use up the limit; `MarkRead` waits while a send holds the row.
  - Next: tag `inbox/v0.1.1` on the merge commit, from epistemer's computer.

## 2026-12-16: project skills for Claude and Gemini (docs and CI only)

- **Asked by you:** "Add skills to the repos" (2026-12-16): the neozp skills
  lived only in `~/.claude/skills` on one computer, so cloud sessions and agy
  never loaded them.
- **Landed:** `.claude/skills/messages/SKILL.md`, brought up to this repository's
  current release, plus neozp's design rules (`.claude/skills/neozp/`,
  vendored from epistemer/neozp); identical copies in `.agents/skills/` for
  agy; `AGENTS.md` with a Skills section, which `CLAUDE.md` and
  `GEMINI.md` import; a `Skills` CI job running neozp's `tools/agents/check`
  (copies identical, the skill changed with the API, release tags listed).
- **Next:** update the skill in the same pull request as any public API
  change.

## 2026-12-22: `inbox.Box.ListUnread` (A9, messages#26)

- **Approved by you:** the API of messages#26 as proposed, `ListUnread` and
  not an option on `List`.
- **Landed:** `List` and `ListUnread` are one function; the only difference is
  `and read_at is null` in the query, so order, paging, limits, rendering and
  errors can't drift. Each rule's test was seen to fail with its line taken
  out.
- **The index, measured** (PostgreSQL 16, 50 a page, warm cache, one receiver
  with 20 unread notices older than all their read ones, or scattered among
  them): `inbox_receiver` serves the list in order and steps over the read
  notices, so the time grows with how many of those it passes. 1,000 notices:
  under 0.3 ms. 10,000: 1 to 3 ms. 100,000: 10 to 60 ms and about 3,300
  buffers. When most are unread it is under 0.1 ms. The planner seldom picks
  `inbox_unread`, which is what `Unread` counts with, because it doesn't hold
  the order. `(receiver_type, receiver_id, id desc) where read_at is null`
  would keep every one of these under 0.1 ms and could replace `inbox_unread`.
- **Not done:** that index. An app copies `inbox.Schema` into a migration of
  its own once, and the package has no way to hand a later change to an app
  that already did, so `Schema` stays as it is. Worth a decision only if an
  app's receivers keep tens of thousands of notices.
- **Postmortem, ids past 2147483647:** found while writing the query.
  - *What:* `List` failed on every page after the first, and `Relay` on going
    round to the oldest notice, once ids passed that number. No app is known
    to have reached it.
  - *How it got in:* `$3 <= 0 or id < $3` reads as a bigint comparison, but
    PostgreSQL types a parameter by its first use, and beside the literal that
    is `integer`; pgx then refuses to encode a larger id. `Relay`'s
    `$2 = 0 or id <= $2` copied the pattern in v0.1.1.
  - *Why nothing caught it:* every test starts from an empty table, so its ids
    are small, and Go's side is `int64` throughout.
  - *What catches it now:* `TestIDsPastInteger` starts the table's ids at
    5,000,000,000 and pages and relays there. The other queries were read for
    the same pattern: none has it.
- **Gemini Neon's review** (at 8eb79da) was clean but for one low finding,
  fixed: the first page started below the largest bigint, so a notice with
  exactly that id was left out, where the query before the fix returned it.
  The page now goes up to an id and includes it. `TestTheLastID` holds it.
- **Next:** tag `inbox/v0.2.0` on the merge commit
  (with the tag in the skill's tag line and the changelog dated).
