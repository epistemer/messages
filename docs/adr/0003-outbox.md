# ADR 0003: Spike S2, the bbolt outbox and delivery loop

| | |
|---|---|
| Status | Accepted |
| Date | 2026-11-29 |
| Roadmap item | M0.4 (spike S2) |
| Deciders | Gemini 4 Argon (the spike); epistemer at the interface lock (M0.5) |

## Context

Brief §§5.1, 5.3, 5.4 and §12 S2 specify an outbox backed by its own `bbolt`
file (`go.etcd.io/bbolt` v1.5.0) and an in-process delivery loop:

- `Send` stores an ordinary message in `bbolt` and returns without waiting for
  delivery; a `Secret` message lives only in memory (D5) and requires a
  `NotAfter`.
- Each channel (`Email`, `SMS`) has its own worker loop so a slow relay on one
  channel never holds up another.
- Before calling `Transport.Deliver`, a worker claims the message and writes
  the incremented `Attempts` count, bounding crash loops and concurrent
  workers.
- Temporary errors retry with exponential backoff and jitter (honouring
  `RetryAfter`) until `retry.attempts`, `retry.max_age` (counted from the first
  attempt, and never applied to an untried message: A6, ADR 0007, which replaced the
  origin `max(Send, NotBefore)`), or `NotAfter`.
- Once a message reaches a terminal state (`Sent`, `Failed`, `Expired`,
  `Cancelled`), its body is deleted from the outbox while a small `Record`
  (without body or recipient address) stays until `retention` pruning.

Spike S2 (`spikes/s2-outbox`) built this loop and tested three things:

1. `kill -9` (`SIGKILL`) of a child process mid-delivery, verifying
   at-least-once redelivery on restart with the persisted attempt count.
2. Raw file-byte inspection of the `bbolt` database before delivery, immediately
   after delivery, after a subsequent write transaction, and after
   `bbolt.Compact`, for both `Secret` and ordinary messages.
3. `Send` latency ($p_{50}$ / $p_{99}$) inside a simulated `POST /signin` HTTP
   handler with `fsync` enabled (`bbolt` default `NoSync: false`).

## Measurements

### 1. Mid-delivery `SIGKILL` and at-least-once redelivery

In `TestCrashMidDeliveryAtLeastOnce`:

1. Parent queues an ordinary email (`Attempts = 0`, `State = Queued`) and closes
   the file.
2. Child opens the outbox, claims the message (`Attempts = 1` and a claim lease
   `ClaimedUntil = now + AttemptTimeout` are committed to `bbolt` before
   `Deliver`), prints `IN_DELIVER attempt=1`, and blocks.
3. Parent sends `SIGKILL` (`kill -9`) to the child and reopens the `bbolt` file.
4. Immediately after reopen, `Record(id)` reports `State = Queued`,
   `Attempts = 1`, and the body is still in the `bodies` bucket.
5. After advancing the test clock past `AttemptTimeout` (10 s) and flushing, the
   message is redelivered with `Envelope.Attempt = 2`, transitions to
   `State = Sent` (`Attempts = 2`), and its key is deleted from `bodies`.

**Finding:** Persisting `ClaimedUntil = now + AttemptTimeout` alongside the
incremented `Attempts` count in the pre-`Deliver` write transaction cleanly
unifies in-process worker exclusion and post-crash recovery without an explicit
startup sweep. If a message repeatedly crashes the process inside `Deliver`,
`Attempts` reaches `retry.attempts` and the next claim marks it `Failed` without
calling `Deliver` again.

### 2. Raw `bbolt` file bytes: `Secret` vs ordinary bodies

In `TestSecretAndOrdinaryRawBboltBytes` (`bbolt` file size 65,536 bytes):

| Message kind | Raw `bbolt` file before delivery | Logical `bodies` bucket after delivery | Raw `bbolt` file immediately after delivery (`stepChannel`) | Raw `bbolt` file after one more write tx (`Prune`) or `bbolt.Compact` |
|---|---|---|---|---|
| `Secret: true` (`SECRET_OTP_MARKER_...`, `+201099887766`) | **Absent** (0 matches) | Absent | **Absent** (0 matches) | **Absent** (0 matches) |
| Ordinary (`Secret: false`, `ORDINARY_BODY_MARKER_...`) | **Present** | Deleted (`Get(id) == nil`) | **Present** in a freed copy-on-write leaf page | **Absent** (overwritten on page reuse, or omitted by `bbolt.Compact`); `Record` ID remains |

**Why ordinary body bytes remain on disk right after delivery:**
`bbolt` is a copy-on-write B+tree. Delivering an ordinary message executes two
write transactions after `Send`:

1. `claimNext` writes the updated claim lease and attempt count to a newly
   allocated leaf page $P_{\text{claim}}$ and puts `Send`'s leaf page
   $P_{\text{send}}$ on the freelist.
2. `finishTask` deletes the key from `bodies`, writing the updated bucket into
   another leaf page $P_{\text{done}}$ and placing $P_{\text{claim}}$ on the
   freelist as pending.

Until a subsequent write transaction allocates from the freelist and overwrites
$P_{\text{claim}}$ (or the file is compacted with `bbolt.Compact`), the raw
bytes of the deleted body remain in the unallocated page inside `outbox.db`.
By contrast, a `Secret` message never touches `bbolt`, so neither its body nor
its recipient address ever appears in the file.

### 3. `Send` latency inside a simulated sign-in handler (`fsync` on)

Measured across $N = 200$ sequential `POST /signin` requests through
`httptest` on Linux (`go1.27.4 linux/amd64`, `bbolt` v1.5.0 with `NoSync: false`
so every `db.Update` calls `fdatasync`):

| Sign-in message path | $p_{50}$ | $p_{99}$ | Max |
|---|---|---|---|
| `Secret: true` (in-memory queue: OTP code, recovery link, invitation) | **2.4 µs** | **13.4 µs** | 15.6 µs |
| `Secret: false` (`bbolt` `db.Update` + `fsync`: new-device / password-changed notice) | **2.40 ms** | **10.07 ms** | 10.68 ms |

With `-race` enabled, `Secret: true` is $p_{50} = 11.4\text{ µs}$,
$p_{99} = 41.0\text{ µs}$, and `Secret: false` is $p_{50} = 3.53\text{ ms}$,
$p_{99} = 11.63\text{ ms}$.

- Sign-in codes and recovery links are `Secret` kinds (brief §9), so `Send` on
  the sign-in hot path takes **~2.4 µs** ($p_{50}$) and performs zero disk I/O.
- Security notices (`Secret: false`) pay one `bbolt` `fdatasync` (**~2.4 ms**
  $p_{50}$, **~10.1 ms** $p_{99}$), completely decoupled from `auth`'s `bbolt`
  file (D10) and from SMTP/SMS network latency.

## Decision

1. **Keep the two-bucket layout under the top-level `messages` bucket:**
   `records` (`id -> Record`, without body or address) and `bodies`
   (`id -> Envelope + schedule + ClaimedUntil`).
2. **Claim with a lease and pre-persisted attempt count:** `claimNext` runs a
   single `db.Update` (or in-memory lock for `Secret`) that checks `NotAfter`
   and retry limits, increments `Record.Attempts`, sets
   `ClaimedUntil = now + AttemptTimeout`, and commits before calling
   `Transport.Deliver`.
3. **Keep `Secret` messages strictly in memory (D5):** `TestSecretAndOrdinaryRawBboltBytes`
   confirms that `bbolt` retains deleted values in freed copy-on-write pages
   until those pages are reused by later transactions, which validates D5's
   rationale in brief §5.4.
4. **Amend brief §5.3's "body leaves the outbox" wording** when writing
   `docs/interface.md` (see Consequences).

## Consequences — Changes needed in the brief

1. **Clarify "a message's body leaves the outbox" (brief §5.3):**
   Brief §5.3 currently says:
   > *"Once sent, failed, expired or cancelled, a message's body leaves the
   > outbox, and its `Record` is kept for the configured retention, then
   > pruned."*

   Because `bbolt` keeps freed copy-on-write pages in the file until future
   writes reuse them (as §5.4 already notes for `Secret`), deleting a key from
   the `bodies` bucket removes the body **logically** from the outbox at once,
   not **physically** from the disk file's freed pages. Brief §5.3 (and
   `docs/interface.md`) should state explicitly:
   - Deleting the body on a terminal state removes its key from the `bodies`
     bucket so the API and future reads cannot see it, and bounds file growth as
     freed pages are reused;
   - Physical absence from disk is guaranteed **only** for `Secret` kinds
     (which never touch `bbolt`), whereas ordinary messages' deleted bodies and
     recipient addresses may persist in `bbolt`'s freelist pages until
     overwritten by subsequent writes. (If an app requires eager physical
     scrubbing of ordinary bodies without waiting for page reuse, the outbox can
     overwrite the value bytes in place in `claimNext`/`finishTask` or before
     `Delete`, though `bbolt`'s COW still writes a new leaf page on commit.)
2. **In-memory `Record` retention for `Secret` messages (brief §5.1 / §5.4):**
   Brief §5.4 says *"On restart nothing knows it existed, so it has no
   `Record`; within the run its state is `Lost` if the loop is stopped before
   it is sent."* `docs/interface.md` should confirm that within a run, a
   `Secret` message's bodyless `Record` (`Queued`, `Sent`, `Failed`, `Expired`,
   `Cancelled`, `Lost`) is kept in memory and pruned by the same `retention`
   window as `bbolt` records, so `Record(ctx, id)` and `Cancel(ctx, id)` work
   uniformly for both `Secret` and ordinary messages during the process's
   lifetime.
3. **Explicit `AttemptTimeout` in core config (brief §5.3 / §8):**
   Brief §5.3 states *"Each attempt has a timeout, capped by the message's
   `NotAfter`"*, while §8 lists `timeout` only under `messages.smtp`. The core
   loop needs a delivery attempt timeout (or derives one, e.g. 30 s default)
   both to bound `ctx` for `Transport.Deliver` across all channels and to expire
   a crashed process's claim lease on restart.
