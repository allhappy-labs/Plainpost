# draft-sync-v1

A Direct draft save's compare-and-set, and a Node draft save's expected revision (issue #37; design `docs/plans/2026-11-19-conversation-state-design.md`, §3.5).
Go only: the core decides (`core/policy/draftsync`), and the apps read the outcome through core-api-v1
(`SyncDraftToServer` answers `draft_conflict` with `draftConflict`, or `DraftServerSynced` with `revision` and
`conflictCopies`), so every case is pending on Swift (`{"swift": …}`).

Each server copy of a draft is a message `Message-ID: <draftID@plainpost.local>` in the account's Drafts folder that
carries `X-Plainpost-Draft-Revision: <n>`. Before it replaces the copy, the core finds the copies
(`UID SEARCH HEADER Message-ID`, then their headers) and decides:

```
revision(copy) = the header's ASCII digits (whitespace around allowed) as an int64; anything else, or none, is 0
newest         = the copy with the highest revision, then the highest UID
base > 0:  no copy                 -> conflict, current 0 (sent, discarded or taken over elsewhere)
           newest.revision != base -> conflict, current newest.revision
otherwise (base matches, or base 0 = not known):
           append at max(draft revision, max(newest.revision, base) + 1)
           replaces = newest.UID when base > 0 (else only the copy the core recorded is erased)
           the other copies stay as conflict copies (keep-both), never erased silently
```

IMAP has no atomic compare-and-set: two devices can both pass the check and leave two copies. The next save sees
both; the winner's writer goes on (keep-both), the other's gets a conflict.

- `fixtures/decision-v1.json`: input `{base, revision, copies: [{uid, revisionHeader?}]}`, expect
  `{action, current, appendRevision, replaces, conflictCopies}`.
- `fixtures/node-base-v1.json`: a Node save's expected revision (`core/policy/draftsync` `NodeSaveBase`, used by the
  router through `wire.Encoder.SetStrictDraftBase`). Input `{base, nodeRevision (null: 404), redoesLostCreate}`,
  expect `{action: save|conflict, expectedRevision, current, readsNode}`:

```
base > 0                                   -> save, expect base (the Node itself refuses a stale one: conflicted)
base 0, the Node doesn't have the draft    -> save, expect 0 (a create: the draft was made here)
base 0, a redone lost create, Node at 2    -> save, expect 2 (what this device's create left)
base 0, the Node holds the draft otherwise -> conflict, current = its revision; nothing is sent. The Node's current
                                              revision is never expected in the base's place: this device never read
                                              the draft at it. Keep my version (SaveDraft.serverBase) rebases onto it.
```
