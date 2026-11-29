# ADR 0006: Protobuf records in the outbox

| | |
|---|---|
| Status | Accepted (2026-11-29) |
| Roadmap item | P1, released in v0.3.0 |
| Decided by | Claude, under [ownership.md](../ownership.md). The rule is epistemer's: binary serialization, such as records in bbolt, is protobuf |

## Context

v0.1.0 and v0.2.0 stored the outbox's records and bodies as `encoding/json`.
No brief, ADR or line of the interface chose JSON. It came with spike S2's
code (ADR 0003), and the progress report of 2026-11-29 (§5.4) found it.
epistemer's standing rule is that binary serialization is protobuf. i18n
(its ADR 0001) and auth (its ADR 0005) follow it. Confab's development outbox
is the only outbox in use, so changing the format now costs the least.

The change must keep every outbox guarantee (interface §2): at-least-once
delivery, secrets never on disk, the logical deletion of bodies, backoff,
expiry and `Compact`. It must also keep every exported name and signature.

## Decision

1. **Records.** `internal/storepb/messages_records.proto`, proto package
   `messages.store.v1`, holds two values:
   - `Record` for `records/<id>`.
   - `Body` for `bodies/<id>`. It holds an `Envelope` with a `Sender`, a
     `Recipient` and a `StringMap`.

   Generation follows i18n's ADR 0001:
   - `protoc` 3.21.x, with `protoc-gen-go` pinned by a `tool` directive in
     go.mod.
   - The generated code is committed, and CI on Linux regenerates it and
     fails on any difference beyond protoc's version line.
   - The file's name starts with `messages_`. protobuf-go registers files by
     path in one process-wide registry and panics when two share a path,
     which is why i18n v0.3.1 and auth renamed their `records.proto`.
     `internal/storepb/path_test.go` keeps the name unique.
2. **Times are `google.protobuf.Timestamp`, not Unix nanoseconds as in
   auth.**
   - Auth's times all come from its own clock. A message's `NotBefore` and
     `NotAfter` come from the app.
   - An `int64` of nanoseconds holds only the years 1678 to 2262. A deadline
     of 9999-12-31, a common way to write "no deadline", would wrap, and the
     message would expire on its first claim.
   - A zero `time.Time` is stored as no timestamp at all, so it reads back
     as zero and not as 1970.
   - Times read back in UTC with their nanoseconds. JSON kept the clock's
     zone offset; the instant is the same.
3. **`Envelope.Data` keeps nil apart from empty.**
   - A protobuf map can't tell a nil map from an empty one, and transports
     show them differently: webpush's payload and dir's file carry
     `"data": null` or `"data": {}`.
   - The map is therefore wrapped in `StringMap`, a message field with
     presence.
4. **No translation tables.**
   - The channel is an enum whose numbers are `messages.Channel`'s bits.
   - The state is stored as its string, since `messages.State`'s values are
     permanent strings of the API.
5. **A decoded value must fit its key.** protobuf decodes an empty value,
   and much else that no `Messages` wrote, without an error. So decoding
   also checks:
   - A record: its ID is the key, its state is one of `State`'s values, and
     its channel is a single channel or unset. Unset happens in one case:
     when a body can't be read and its record can't either, `claimNext`
     stores a `Failed` record that names only the ID.
   - A body: it has an envelope whose ID is the key, on a single channel.

   A value that doesn't fit is corrupt, as an undecodable one was before.
   The loop fails it with `ReasonCorrupt`, and nothing panics (`FuzzDecode`).
6. **A layout version.** `meta/version` under the top bucket holds one byte,
   `1`, as auth's store does. `New` writes it in the transaction that
   creates the buckets.
7. **An existing JSON outbox is upgraded.** When `New` finds no version, it
   rewrites every value as protobuf and writes version `1`. All of this
   happens in its one write transaction, so the upgrade is whole or not at
   all. `New` fails and changes nothing in three cases:
   - a value isn't v0.2 JSON or doesn't fit its key;
   - the version is above `1`;
   - the version isn't one byte.

   The error names the value and says to move the file aside.

## Why upgrade rather than refuse

- **At-least-once delivery holds across the upgrade.** A message queued in a
  v0.2 file is delivered after the upgrade. It keeps its attempt count, its
  claim lease, its backoff, its schedule and its deadline. Refusing would
  leave the operator two choices: delete the queued messages, or go back to
  v0.2 to drain them.
- **The cost is small.** `outboxupgrade.go` holds frozen copies of v0.2's
  JSON shapes, so `Record` and `Envelope` can change without changing what an
  upgrade reads.
- **It is tested against real bytes.** `testdata/outboxv020`, a module of its
  own that requires messages v0.2.0, wrote `testdata/outbox-v0.2.0.json`. It
  holds one message in each state:
  - queued, scheduled, in flight and backed off;
  - push with a map, with an empty map and without one;
  - a deadline in 9999;
  - the four terminal states.

  `TestUpgradeV020Outbox` upgrades the file. It then checks every record,
  and delivers each queued message with the attempt number v0.2 would have
  given it.

## Alternatives

- **Refuse a JSON outbox with a clear error.** It needs less code, but
  queued messages are lost or must be drained with v0.2 first. Rejected on
  the guarantee.
- **Recognise JSON per value** (it starts with `{`). Rejected as fragile:
  `0x7B` is also a valid protobuf tag (field 15, a group). The version is
  explicit.
- **New bucket names for the protobuf layout.** Then v0.2 would see an empty
  outbox after a downgrade instead of failing messages. Rejected: it departs
  from ADR 0003's layout and auth's pattern for a downgrade that isn't
  supported.
- **Unix nanoseconds, as in auth.** Rejected on their range (decision 2).

## Consequences

- **Downgrading isn't supported.** v0.2 can't read protobuf:
  - It marks every queued message `Failed` with `corrupt_record` and deletes
    its body.
  - Its `Record` returns a decoding error.

  Copy the file before the first start on v0.3 if you might go back.
- **Old bodies linger on disk.** The upgrade rewrites every value once. The
  old JSON bodies stay in freed pages until later writes reuse them or
  `Compact` drops them, as with every deleted body (ADR 0003).
- **Changing the `.proto` file needs** `protoc` 3.21.x and libprotobuf-dev,
  which holds `google/protobuf/timestamp.proto`. Nobody else needs either.
- **No exported name or signature changes.** `New` can now fail in the cases
  of decision 7. That is a clarifying amendment, A5 in interface §12.
- **The spike keeps its JSON.** Spike S2's code in `spikes/s2-outbox` is the
  record of the spike, so it stays as written.
- **The upgrade code can go later.** It stays while a v0.1 or v0.2 outbox
  may exist. Removing it would turn the upgrade into a refusal, and that is
  a later decision.
