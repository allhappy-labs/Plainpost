# conversation-objects-v1

The conversation-object channel (issue #25; design `docs/plans/2026-11-19-conversation-state-design.md`, §2.3 and
§3.3): per-member and shared state on a conversation that isn't provider truth (read, pin, snooze, reminder,
assignment, status, labels, comment, activity, shared draft, replying). Go only so far: the Node store (slice 7) and
the core's sync (slice 8) build on `core/policy/convobjects`; the apps will read objects through core-api-v1, so every
case is pending on Swift (`{"swift": …}`).

`conversation-object.schema.json` is the wire IDL: `object` (a stored record, `kind: conversation-object.v1`),
`write` (a put or delete, `kind: conversation-object-write.v1`), the Node API's `changesRequest`, `changesResult`,
`writeRequest`, `writeResult` and `conflict`, and one `<kind>Payload` per kind of v1. Codegen emits
its bounds and enums (constants mode, Go only: `protocol/gen/conversationobjectsv1`). The rules the schema can't say
are the reader's, pinned here:

- **IDs**: `s.` + hex(SHA-256("plainpost.conversation-object.v1" 0x00 scope 0x00 objectKind 0x00 owner 0x00
  conversationKey))[:40] for single-valued kinds (scope in its base64url form, conversationKey the anchor the object
  was created with, so it can't change); `a.` + a lowercase UUIDv4 for append kinds (comment, activity). A known
  kind must use its cardinality; an unknown kind takes the one its ID names.
- **Envelope**: scope is a logical mailbox (32 bytes, unpadded base64url, not all zero); `keys` is 1-32 keys, the
  anchor first and the rest ascending and distinct; revisions are canonical decimals compared for equality only
  (`"0"` as a base creates; a record's is at least 1); timestamps are UTC whole seconds; the payload is unpadded,
  canonical base64url of at most 16384 bytes, empty exactly on a tombstone, and a known kind's must match its
  schema. pin, snooze and reminder are owner-only; every other known kind is scope-visible. A scope-visible object on
  a local (`cvl_`) anchor is refused (`local-key-team-visible`). `actor` is a placeholder: issue #24's actor is still
  in design, so any JSON object is accepted and kept.
- **Fold** (the store's model): a write's `baseRevision` must be the record's revision (`"0"` when there is none),
  else `conflict` with the current record (or `null`); deleting a record there isn't is refused; owner, kind,
  visibility and anchor never change; an owner-only object is written by its owner only (`unauthorized`); a live
  single-valued write whose keys meet another live single of the same scope, kind and owner is a `conflict` with it
  (§2.3: two anchors can't make two assignments). Each scope has one revision counter. Tombstones keep no payload.
- **View** (a reader of one thread): the live records of a known kind in the reader's scope, scope-visible or owned
  by the reader, whose keys meet the thread's key set; singles of one kind and owner fold to the highest
  `(updatedAt, objectID)`; the result is in `(createdAt, objectID)` order.

- **Node API** (`conversation_objects.v1`; slice 7): `POST /v1/conversation-objects/changes` takes a
  `changesRequest` (scope, `since`, `limit` 1-200) and answers a `changesResult`: the scope's records after `since`
  that the asker may read, tombstones included, in revision order; owner-only records of another principal are left
  out but the cursor passes them; `revision` is the next `since` (the last record's when `more`, else the scope's
  head); a `since` past the head is `stale_cursor` (start over from 0). `POST /v1/conversation-objects/write` takes a
  `writeRequest` (an `operationID` and the write) and answers a `writeResult` (the stored revision and times; an
  exact retry answers the same), `409` with a `conflict` body (the record the write lost to, or `null`), or a
  problem: `invalid_request`, `unauthorized`, `conflict` without a body (the operation ID was used for another
  request). The Node keeps an actor of at most 4096 bytes. Who may write what is the Node's (its scope check): the
  scope is one of the account's logical mailboxes; a person writes objects they own, or scope-visible ones the team
  (the tenant's account ID) owns; principals are a person's trust v2 person ID (lowercase UUID) or the team's.

Refusals carry a node-sync-v1 problem category (`invalid_request`, `unauthorized`) and a stable reason.

- `fixtures/envelope-v1.json`: decode, validate, encode a record or a write (`accepted` is the encoding, equal as
  JSON to the input) or the refusal.
- `fixtures/object-id-v1.json`: the single-valued derivation, the append ID from 16 random bytes, and which strings
  are append IDs.
- `fixtures/fold-v1.json`: seeded records, writes in order, and views → each write's result, every record afterwards
  and each view's object IDs.
- `fixtures/changes-v1.json`: writes in order, then changes requests by a principal → each page or the refusal.
- `fixtures/api-v1.json`: decode, validate, encode an API document, or the refusal.

Expects are written by hand from the rules above; encodings and `s.` IDs are computed from the formulas. Readers:
`core/policy/convobjects` `TestVectorConversationObjectEnvelope`, `TestVectorConversationObjectIDs`,
`TestVectorConversationObjectFold`, `TestVectorConversationObjectChanges`, `TestVectorConversationObjectAPI`; the Node's
store against Postgres, `internal/node/postgres` `TestVectorLiveConversationObjectFold` and
`TestVectorLiveConversationObjectChanges`.
