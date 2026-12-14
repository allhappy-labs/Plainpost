# node-client-v1

The device side of the Sync Node, captured from today's Swift client (`Sources/PlainpostNodeMailMode`,
`NodeSessionTransport`, `NodeMailMutationEncoder`, `NodeReachabilityHysteresis`) as the acceptance test for the core's
Node client (Spec A phase 6, `core/nodeclient`; plan `docs/plans/2026-11-11-core-phase6-node-client-plan.md`,
decision 15). Go must meet every case before a host switches to it (P6-h1/h2). The Swift capture reader is deleted
with the Swift client (P6-f), and the family becomes Go only.

| Fixture | Pins | Swift source | Go reader (phase 6 batch) |
|---|---|---|---|
| `fixtures/router-v1.json` | the route rule, Node dispatch and settle, Direct dispatch, ordering, recovery | `MailIntentRouter` | `core/nodeclient/router` (`TestVectorRouter`, P6-r1/r2) |
| `fixtures/reachability-v1.json` | probe traces → flips under both policies, the supervisor's sequence, the source-flip refusals | `NodeReachabilityHysteresis`, `NodeReachabilitySupervisor`, `replaceMailSource` | `core/nodeclient/reach` (`TestVectorReachability`, P6-fb; the `sendHeld` cases P6-r2) |
| `fixtures/backoff-v1.json` | Direct deferral and mirror back-off schedules, the "unreachable" streak | `MailIntentRouter.directDeferralBackoff` and its limits, `NodeMailMirrorBackoff`, `NodeMailMirrorLoop` | `core/nodeclient/router` and `core/nodeclient/mirror` (`TestVectorBackoff`, P6-r1, P6-m) |
| `fixtures/mirror-pass-v1.json` | scripted Node mail → the requests a pass makes and the mirror it leaves | `NodeMailMirror` over `FakeNodeMailServer` | `core/nodeclient/mirror` (`TestVectorMirrorPass`, P6-m) |
| `fixtures/lane-v1.json` | the session lane: custody state, sequences, recovery, the broker's lane rules | `NodeSessionTransport`, `SyncNodeEndpointStore`, `NodeSessionBroker` | `core/nodeclient/session` (`TestVectorLane`, P6-t); the scheduled-job window also through `SubmitScheduledJobOperation`, `core/nodeclient/router` (`TestVectorScheduledJobWindowThroughTheRouter`, P6-r2) |
| `fixtures/encoder-v1.json` | mail intents → the signed mutation operation (its unsigned part) | `NodeMailMutationEncoder` | `core/nodeclient/wire` (`TestVectorEncoder`, P6-r1) |

## Case shape

The envelope and case keys are `Protocol/README.md`'s. `vectors.schema.json` pins only the shapes every fixture
shares (`$defs.input`, `$defs.expect`: a scenario case or a table case); it has no per-fixture `$defs`, so a fixture's
own vocabulary is its `description` (below), not the schema. Three kinds of case:

- **A table case** is one call of a pure rule: its `input` names the rule (`kind`) and its arguments; `expect` is the
  answer (`directDeferral`, `mirrorBackoff`, `hysteresis`, `flip`, `appRoute`, `constants`, the encoder's cases).
- **A scenario case** is a self-contained world (`setup`) and a list of `steps`, run in order. Each step is an object
  with an `op` (lower camel case) and that op's arguments. `expect.trace` has one entry per step, in step order: what
  that step returned and what changed, in the fixture's observation keys. `expect.final`, when present, is the state
  after the last step.
- **A constants case** pins the timing and limits the scenarios rely on, as Swift declares them (`"kind": "constants"`).

Each fixture's `description` lists its kinds, its step ops with their arguments, and its observation keys. That list
is the fixture's vocabulary: a reader refuses an op or kind it doesn't know (an unknown op is a failure, never a
skip), and a new op is added to the description in the same commit as its first case.

## Conventions

- **Time is explicit.** Every clock is injected and starts at 0. Durations and instants are integer milliseconds
  (`…Ms`) or whole seconds (`seconds`, `…Seconds`) as each key says. `advance` moves the injected clock; nothing reads
  the wall clock. The Swift reader runs each scenario on the test clocks the Swift tests use
  (`ReachabilityTestClock`, `RouterTestClock`, the broker's pause clock).
- **Fixed identities.** The session's Node is `40000000-0000-4000-8000-000000000917`; another Node is
  `40000000-0000-4000-8000-000000000999`. Logical mailboxes are named `A` (32 bytes of `0x11`), `B` (`0x22`) and
  `foreign` (`0x33`), base64url without padding on the wire. Account `i` of a scenario is `acc-<i>` with
  `user<i>@example.test`; account 0 is bound to `A`, account 1 to `B`. The client ID is
  `11111111-2222-3333-8444-555555555555` and the account ID `00112233-4455-6677-8899-aabbccddeeff`: the IDs a signed
  operation carries. The lane's session (lane-v1) uses UUIDv4 IDs instead, because the signed-request transcript
  refuses others: account `11111111-1111-4111-8111-111111111111`, client `33333333-3333-4333-8333-333333333333`
  (a mutation body's operation in lane-v1 keeps the IDs above). Messages, drafts and jobs are named by a case-local
  `ref`; a reader maps each to the IDs its own store gives them.
- **Requests** are written `"<METHOD> <path>"`, as the client put them on the wire, in order. A request that never
  reached the scripted Node (it was unreachable) is suffixed ` (unreachable)`, in every fixture. A request the Node got
  whose answer was lost after dispatch carries no suffix.
- **Signed bytes.** An operation is pinned as its canonical JSON with `signature` dropped and `issuedAt` replaced by
  `"<issued-at>"`; the signature and issue time belong to custody (node-session-v1 pins them). encoder-v1 also pins
  each operation's exact bytes, `canonicalBase64`: the canonical JSON of the unsigned operation (what custody signs)
  with `issuedAt` set to `2027-01-15T08:00:00Z`, base64 (standard, padded). A signed request's transcript digest is not
  pinned except where a case names it.
- **Custody** (lane-v1) is pinned as state, not as calls: after each step, the endpoint record's `nextSequence`, its
  `pending` request (`sequence`, `method`, `path`, `replayBody` kept or not) and its `retainedMutation`
  (`idempotencyKey`), as `SyncNodeEndpointStore` keeps them and as the core's custody port (`nodeSessionPending`)
  reports them.
- **States and routes** use the journal's names (`pending`, `dispatching`, `admitted`, `uncertain`, `confirmed`,
  `failed`, `unconfirmed`; routes `node` and `direct`). Errors are named, never worded: a case pins a refusal's kind
  and, only where the copy is the behaviour (a row's failure reason the user reads), its message.

## Pending

A case today's Swift can't express or doesn't meet is pending for Swift only (`{"swift": "P6-…"}`), with an `expect`
written by hand from the plan's decision; the Go reader checks it. The marker names the batch that brings the
behaviour. Every such case is listed in the fixture's `description` and in the plan's P6-v1 as-built note. Go-side
pending markers (`{"go": "P6-…"}`) are added by the Go batches if a case lands before its reader.

Direct accounts on the router (client-runtime design `docs/plans/2026-11-19-client-runtime-design.md`, §2 and §6, slice
A1): router-v1's `direct` account cases pin a pure Direct account's change journaled and shown before any provider call,
its undo window (`notBefore`, O2), dispatch on the copy the change took out, each conflict row of §2.3, cancel, undo and
the inverse, and the retry horizon (O3). They were written by hand from the design before the Go code (slice A1) and Go
meets them since slice A2 (`core/nodeclient/router/direct_account.go`), which removed `direct-account-is-refused`. The
fixture's `description` lists their ops and observations.

Routed scheduling (core-account-registry design §3 and §3.1, CR-7): router-v1's `schedule-…` cases pin the routing
table of `ScheduleMail` and its update, cancel and read (`core/nodeclient/router/schedule_route.go`): a Direct account's
snooze and Remind Me on the device on every platform, its Send Later and follow-ups on the device only where
`setup.deviceJobs` lists them (else `needsSync`), a Node account's jobs as signed scheduler operations whatever
`deviceJobs` say, `nodeLacksFeature` from the Node's read capabilities, `nodeUnreachable` in fallback or without a
reachable client, and the idempotency key stable across a retry after a lost answer. They are Go only (the apps ask the
core), read by `schedule_vector_test.go` through `TestVectorRouter`.

## Readers

- Swift: none since P6-f. The capture reader (`NodeClientVectorCaptureTests`, which drove the Swift client's test
  harnesses) was deleted with the Swift Node client; the family is Go only. Its `expect` values stay as captured (or
  as written by hand from the plan, for the cases that were pending on Swift).
- Go: one `TestVector…` per package, through `contracttest.Run`, against `core/nodeclient/nodetest` (P6-v2), which
  replays the same scripted Node.

Cases live in `Scripts/contract-vectors/node-client-v1-<stem>.json`; `Scripts/generate-swift-captured-vectors.py`
writes the fixtures from them, taking each `expect` from a capture run or from the case list (`docs/testing.md`,
"Contract vectors"). Every case's `doc` names its Swift source (a test or a line).
