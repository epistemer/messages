# Review 0002: protobuf records (ADR 0006, P1)

2026-11-29. Reviewer: GPT-OSS 120B (Medium), through agy, about 79k tokens.
The plan was a Gemini review. Every Gemini model, Flash included, was
quota-exhausted for the next 38 minutes, each probed with a one-word
`delegate`. epistemer's rule is never to wait for a quota, so the strongest
available model of another family ran instead. The reviewer had the code
diff without the generated `.pb.go`, ADR 0006, interface §2 items 1–3, the
`ReasonCorrupt` line of §5.3, and the change's constraints.

Nine findings. None led to a change. Each answer was checked against the code.

| # | Severity | Finding | Answer |
|---|---|---|---|
| 1 | critical | `openLayout` dereferences a nil `meta` bucket on a fresh file | Rejected. `New` creates `meta` with `CreateBucketIfNotExists` in the same transaction, just before it calls `openLayout`, its only caller. Every test opens a fresh file |
| 2 | critical | The upgrade holds every key and value in memory before writing | Rejected. A bbolt write transaction keeps every page it changes in memory until commit, so writing value by value would save nothing. The upgrade must be one transaction to be whole or not at all. An outbox stays small: bodies go at a terminal state, and records after `retention` |
| 3 | major | A record whose channel has several bits is refused | As intended. `Send` stores single channels only, so such a record wasn't written by messages. The upgrade refuses it and changes nothing (ADR 0006, decisions 5 and 7) |
| 4 | major | `claimNext` deletes a corrupt key while a cursor is open | Rejected. The scan breaks out of the loop before the delete and never uses the cursor again. That code is unchanged from v0.2 |
| 5 | minor | The drift check runs on Linux only | As in i18n's ADR 0001 and in auth: only maintainers and Linux CI generate. The generated code is the same on every OS |
| 6 | minor | No test of an empty but present map | Already covered. `TestCodecRoundTrip`'s "push with an empty map" and the upgrade's `push_empty_data` compare with `reflect.DeepEqual`, which tells nil from empty. Removing the empty-map case from `decodeBody` fails both tests (checked by mutation) |
| 7 | minor | Error messages are matched by substring | Kept. What the operator needs, the key and the remedy, is what the test checks. A sentinel would add an exported name, which is an amendment |
| 8 | speculative | Use a cursor instead of `ForEach` in the upgrade | Rejected. The walk doesn't write; the writes come after it, as its comment says |
| 9 | speculative | A zero time means "no deadline" | As in v0.2. `NotAfter`'s zero value has always meant no deadline (interface §5.1), and the `.proto` file says how zero is stored |

Checked by Claude in the same session:
- **Mutations.** Three deliberate bugs were each caught by the new tests:
  - an empty map read back as nil;
  - a missing timestamp read back as 1970;
  - no fit check on bodies.
- **Fuzzing.** `FuzzDecode` ran for 30 seconds without a panic.
- **v0.1.0 versus v0.2.0.** Between the two tags only `send.go` changed (the
  nil translator), so the upgrade reads v0.1.0's files as well.
