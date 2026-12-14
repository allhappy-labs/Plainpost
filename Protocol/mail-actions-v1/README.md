# mail-actions-v1

The action contract (issues #27 and #28; design `docs/plans/2026-11-19-agent-actions-design.md`, sections 2, 4 and 6):
one schema'd list of what can be done to mail, and the one policy decision every surface goes through. This is slice
4: the change-class mail actions and the pure rules in `Services/PlainpostGo/core/policy/actionpolicy`. Slice 5
executes them: `Services/PlainpostGo/core/actions` behind core-api-v1's `ActionCatalog`, `ReadAction` and
`PerformAction` (`Protocol/core-api-v1/README.md`, "The action contract").

`mail-actions.schema.json` is the IDL (codegen `types` mode): one `$def` per action whose `kind` is the action ID, with
an `x-plainpost-action` annotation, and `action`, the closed union of them all. Codegen emits the types and the
catalogue (Swift `MailActionsV1.catalog`, Go `mailactionsv1.Catalog()`). New actions and optional parameters are
additive; changing or removing one is a `v2` family (design, section 3.5).

## Catalogue

Every action here is `capability: change`, `effect: core`, `targets: messages` (at most 500), `confirm: policy`,
`undo: inverse` with `windowSeconds: 600`, `readsUntrusted: false`. Each takes `messageIDs` (1 to 500, unique).

| ID | toolName | Other parameters | Inverse |
|---|---|---|---|
| `mail.mark_read` | `mark_read` | — | `mail.mark_unread` of those that were unread |
| `mail.mark_unread` | `mark_unread` | — | `mail.mark_read` of those that were read |
| `mail.flag` | `flag` | — | `mail.unflag` of those that weren't flagged |
| `mail.unflag` | `unflag` | — | `mail.flag` of those that were flagged |
| `mail.archive` | `archive` | `shownIn?` | move back |
| `mail.unarchive` | `unarchive` | `shownIn?` | move back |
| `mail.move` | `move` | `destination`, `shownIn?` | move back |
| `mail.trash` | `delete` | `shownIn?` | move back |
| `mail.spam` | `mark_spam` | `shownIn?` | move back |
| `mail.not_spam` | `mark_not_spam` | `shownIn?` | move back |
| `mail.label_add` | `add_label` | `labelID` | `mail.label_remove` from those that didn't have it |
| `mail.label_remove` | `remove_label` | `labelID` | `mail.label_add` to those that had it |

Tool names keep today's Ask Mail names (`delete` for trash). Not here yet: `mail.snooze` and `mail.mute` (slice 11,
with their own inverses; Node snooze waits on #30), `mail.erase` (erase class), and the read, draft, send and shell
actions (slices 6 to 11).

## Rules the schema can't say

**Validate** (`fixtures/validate.json`): the generated decoder checks members (exact names, none unknown, the `kind`
const); `Validate` adds the bounds, in schema property order, first problem only: `messageIDs` count (`too_few`,
`too_many`), each ID's length (`too_short`, `too_long`, in Unicode code points, field `messageIDs[i]`), duplicates
(`duplicate`, the second occurrence), then `destination`, `shownIn`, `labelID`. No member is nullable (`malformed`).
A kind this build doesn't list is `unknown_action`; anything else the decoder refuses is `malformed`.

**Decide** (`fixtures/policy.json`), in order:

1. A `shell` entry: deny `shell_effect` (the core never performs one).
2. An unknown origin: deny `unknown_origin`.
3. The actor is `{origin: human | agent | rule, runID?, surface?}` (team-foundations design, sections 2.7 and 7). The
   design's `external` kind is `origin: agent` on any surface other than `agent_chat` (`mcp`, `cli`, `local_api`, or
   one this build doesn't know); an agent with no surface is the app's own runner. External needs a grant
   (`grant_required`). A grant, whoever brings it, must be in force (`grant_revoked`; `notBefore ≤ now < expiresAt`,
   else `grant_not_yet_valid` / `grant_expired`), cover every target mailbox (`grant_mailbox`), and hold the class
   (`capability_not_granted`).
4. The matrix (design, section 4.2; owner decision O1 B):

| Actor | read | draft | change | send | erase |
|---|---|---|---|---|---|
| human | allow | allow | allow | allow | confirm `erase` |
| agent, attended, clean | allow | allow | trash: confirm `trash`; > 25: confirm `bulk_change`; else allow | confirm `send` | deny |
| agent, attended, tainted | allow | confirm `new_recipients` if anyone isn't in the conversation | trash: confirm `trash`; > 1: confirm `tainted_bulk`; a target not read or shown in the run: confirm `tainted_unscoped` | confirm `send` | deny |
| agent, unattended | allow | queue `unattended` | trash: queue `trash`; tainted: queue `tainted_change`; > 25: queue `bulk_change` | queue `send` | deny |
| rule | allow | deny | allow | deny | deny |
| external | allow | allow | > 25: queue `bulk_change`; else allow | queue `send` | queue `erase` |

   Trash is `mail.trash`, or a move the core found lands in Trash (`facts.destinationIsTrash`). Deny is
   `not_permitted`.
5. An entry with `confirm: always` turns allow into confirm `confirm_always`.
6. A confirm nobody can answer now (external, or `attended: false`) becomes queue with the same reason.

Confirm and queue carry a card: `targetCount`, `destination`, `trash`, `newRecipients`, and `showBody` on every send.

**Inverse** (`fixtures/undo.json`): computed from the targets' state recorded before the change (folder, read, flag,
labels) and the account's role folders. The moves (`archive`, `unarchive`, `move`, `trash`, `spam`, `not_spam`) undo
as one `mail.move` per folder the copies left, in the order of each folder's first target, `shownIn` the folder they
went to; a copy already at the destination, and a target with no recorded state, are left out. The inverse may be
empty. The entry expires at `now + windowSeconds`. A role folder the account lacks is `missing_role`.

The undo kinds as the client-runtime design (section 2.6) names them: `inverse` is *invertible* (Undo cancels the
queued change while it hasn't begun dispatching, and journals these inverses after; client-runtime O2 b: a change
leaves after the undo window), `cancel` is *cancellable* only (Undo Send), `none` is not undoable (erase, send after
its window). The 600 s is the undo stack's 10 minutes (client-runtime O1 b). An inverse names the IDs the action
named; where a provider gives a moved copy a new ID, the executor substitutes it (slice 5).

**Taint** (`fixtures/taint.json`): a result is `untrusted` when it is `done` or `partial` and its entry
`readsUntrusted`; the run is tainted from then on, and an external actor's run always is. Decide reads it as
`context.tainted` on the next call.

## Fixtures and readers

`source: spec`; every expect is written by hand from the rules above. Entries of later slices (read, draft, send,
erase, shell) are written out in the cases; an entry this catalogue has is named by ID, and the reader refuses a
written-out copy of it, so the vectors follow the generated catalogue.

- `fixtures/validate.json`: an action's JSON → `accepted` (encoded again) or `refused` (reason, field).
- `fixtures/policy.json`: entry, actor, grant, context, facts, now → verdict, reason, card.
- `fixtures/undo.json`: action, state before, now → inverse actions and `expiresAt`, or `missing_role`.
- `fixtures/taint.json`: an actor and a run's results → each result's `untrusted` and the run's taint after it.

Go readers: `core/policy/actionpolicy` `TestVectorMailActionValidate`, `TestVectorMailActionPolicy`,
`TestVectorMailActionUndo`, `TestVectorMailActionTaint`. Swift: `MailActionsBridgeVectorTests` (PlainpostCoreBridgeTests,
in `VECTOR_TESTS`, macOS and iOS) sends every case to the core's own rules through core-api-v1's
`DebugMailActionVector` (`actionpolicy.CaseExpect`, which `TestCaseExpectMatchesEveryFixture` holds to the Go readers),
and round-trips each accepted action through the generated `MailActionsV1.Action`. The rules have one implementation,
the core's: the apps never decide an action's policy themselves. `PerformAction` on a seeded core is pinned by
core-api-v1's `calls-actions.json` (both call readers) and `core/ffi/submit_actions_test.go`.
