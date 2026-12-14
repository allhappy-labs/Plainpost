# node-sync-v1 problems

Every protocol failure uses the closed `node-sync.problem.v1` shape and exactly
one category, and optionally one closed `reason` (see below). Problems carry no
provider error text, host name, storage location, credential, session value, or
internal operation detail.

| Category | Meaning |
| --- | --- |
| `invalid_request` | The request body, path-bound input, or canonical wire form is invalid. |
| `unauthorized` | The authenticated session principal cannot use the requested object. |
| `conflict` | A valid request conflicts with current durable state. |
| `stale_cursor` | The supplied opaque cursor cannot continue this compatible revision. |
| `unavailable` | A bounded dependency is unavailable; clients must not infer provider details. |

The HTTP adapter owns status-code mapping. It must not add problem categories or
return mutable diagnostic fields.

## Problem reasons

A failure the mail provider (or the Node's own configuration) caused may carry
one optional `reason`, omitted when absent and never null, so the app can say
what went wrong. It is a closed vocabulary that names no host, address or
credential. Provider import, Google authorization and status answers use it;
`/v1/mail/accounts` reports the same vocabulary per account.

| Reason | Meaning |
| --- | --- |
| `provider_dns` | The mail server's name did not resolve. |
| `provider_unreachable` | The connection to the mail server was refused or had no route. |
| `provider_timeout` | The mail server did not answer in time. |
| `provider_tls` | The TLS handshake or the server's certificate failed. |
| `provider_protocol` | The mail server answered something the Node cannot use. |
| `provider_authentication` | The provider refused the credential. |
| `provider_rate_limited` | The provider asked the Node to slow down. |
| `provider_unavailable` | The mail server failed or closed the connection. |
| `node_misconfigured` | The Node lacks the configuration this needs (for example its Google OAuth client). |
| `credential_subject_left` | The person who signed this mailbox in has left the team: someone still in it signs in again. Only `/v1/mail/accounts` reports it, on an `authentication_required` account. |

A draft upload's `conflict` carries one of these, so the app can tell a bound
it cannot get past from bytes it can send again (`/v1/mail/accounts` never
reports them):

| Reason | Meaning |
| --- | --- |
| `draft_upload_quota` | The account's unexpired uploads would exceed 160 MiB; the same upload cannot succeed until earlier ones are used or expire. |
| `draft_upload_digest_mismatch` | The completed chunks do not hash to the upload's digest; the upload is gone and may be sent again from the start. |
| `draft_upload_chunk_conflict` | A chunk differs from the chunk already stored at its offset. |

A hosted Node refuses with one of these, so the app can say what a person
can't do yet (`/v1/mail/accounts` never reports them):

| Reason | Category | Meaning |
| --- | --- | --- |
| `provider_method_unavailable` | `invalid_request` | This Node doesn't offer the provider method asked for (for example Gmail OAuth on a hosted Node without it). |
| `hosted_paused` | `unavailable` | The hosted service is paused. |
| `hosted_suspended` | `unavailable` | The hosted service is suspended: refused as a pause is, and the apps say it is turned off for this account. |

`hosted-lifecycle.md` says what each lifecycle state does.

A provider import that clashes with an account already on the Node says why
when the clash is the sign-in (`/v1/mail/accounts` never reports it):

| Reason | Category | Meaning |
| --- | --- | --- |
| `provider_sign_in_mismatch` | `conflict` | The Gmail account is already on this Node with the other sign-in (Google OAuth or an app password). Remove it, then add it again. An app password for the same logical mailbox that holds the account with Google OAuth is not a mismatch: it switches in place (`mail-mode.md`, "Gmail app password"). Other import conflicts (a role path, an identity on another account) carry no reason. |

A hosted Node's per-tenant sending caps (spec §12.5) say which one stopped the
request:

| Reason | Category | Meaning |
| --- | --- | --- |
| `sending_limit_reached` | `conflict` | The account has used its day's scheduled sends (it passes as earlier ones age past 24 hours), or a message names more recipients (To, CC and BCC together) than the Node allows (change the message). A scheduled send that reaches the recipient cap fails with the Node's reason text instead. |

A Node's mailbox cap (`PLAINPOST_NODE_MAILBOXES_PER_TENANT`, off unless set)
refuses an account past it (`/v1/mail/accounts` never reports it):

| Reason | Category | Meaning |
| --- | --- | --- |
| `mailbox_limit_reached` | `conflict` | The tenant already holds as many provider accounts as the Node allows, so a provider import, Google assignment or generic session for a new account is refused. `mailboxLimit` in `node-sync.mail-capabilities.v1` names the number (`mail-mode.md`). A new credential for an account already on the Node is never refused for it. |
| `client_update_required` | `invalid_request` | The client's protocol level is below the lowest the Node serves it, or the request has no `Plainpost-Client` header (HTTP 426). The problem carries `minimumProtocol`, that lowest level. Asking again as the same client gets the same answer: the app tells the person to update Plainpost. See "Version handshake". |

The admin-only routes (`GET /v1/account/data-export`, `POST /v1/operations/backup`,
`POST /v1/operations/erase`) answer a device that is not an admin with `403` and category
`unauthorized`, no reason, before reading a body or starting any work.

The account data export (`GET /v1/account/data-export`) has one reason of its own:

| Reason | Category | Meaning |
| --- | --- | --- |
| `data_export_too_large` | `conflict` | The account's data would not fit the 7 MiB export document. Nothing partial is sent; see `data-export.md`. |

A hosted Node's scheduled erase (`erase_schedule.v1`, `POST /v1/account/erase-schedule/cancel`)
has one reason of its own:

| Reason | Category | Meaning |
| --- | --- | --- |
| `erase_underway` | `conflict` | The scheduled erase has begun, so it can no longer be cancelled. See `erase-schedule.md`. |

The strict codec rejects any other value; the app's reader reads one it
doesn't know as unknown.

## Version handshake

Every request a client makes on the Node's client listener, and every answer, carries the protocol level of the side
that sent it
(`docs/plans/2026-11-19-team-foundations-design.md` §3.2, decision D4; `protocol/handshake` in Go, `NodeHandshake` in
Swift; `Protocol/node-session-v1/fixtures/handshake-v1.json` pins the rules for both).

| Header | Sent by | Value |
| --- | --- | --- |
| `Plainpost-Client` | every request | `<platform>/<appVersion> protocol=<level>`, for example `ios/1.4.0 protocol=1`. Platform is a lower-case name (`ios`, `macos`, `android`, `windows`, `agent`, `linux`); the version is the app's own release, for a person reading the Node's log. A further `name=value` word after the level is for a later level and is skipped. |
| `Plainpost-Features` | a request whose client names features | Feature strings (`name.vN`), ascending and distinct, separated by single spaces. `mutation_recorded.v1` says the client understands a mutation answered `recorded` (it was the `Plainpost-Mutation-Answers` header). `delta_account_reset.v1` says it reads a mail delta page's `resetAccounts`: its all-account delta cursor is bound per account, so a scope change resets only the accounts it touched (`mail-mode.md`, issue #84). `user_record_generation.v1` says it reads a user-record changes page's `generation` and starts over when it changes (issue #84). `bulk_mail_listing_summary.v1` says it reads a `bulk_mail` job in `POST /v1/scheduled-jobs/read` as `payloadBytes` and `payloadDigest` (SHA-256) instead of its payload, which the Node then never lists (#46): a client that doesn't name it is listed only the `bulk_mail` jobs of at most 16384 payload bytes, so a listing of core bulk intents (163840 bytes each) stays within the 1 MiB response cap; `POST /v1/bulk-mail-jobs/read` reads one job's messages (`scheduled-mail-v1/fixtures/listing-v1.json`). A client that names none of them keeps today's answers. |
| `Plainpost-Node` | every answer | `protocol=<level>` |

None of it is signed: the headers choose between answers the session is entitled to anyway. The protocol level is one
integer for the whole node-sync surface. It rises when a strict family changes in a way an older reader cannot skip,
or when a new signing kind or role appears. Level 1 is the first, and may change freely until the clean-break cutover
freezes it.

**What the Node does.** A request without `Plainpost-Client` is below every minimum: `client_update_required`. A
`Plainpost-Client` or `Plainpost-Features` it cannot read makes the request invalid (400 `invalid_request`). A client
below the lowest level the Node serves it gets `client_update_required` (426) with `minimumProtocol`, and reaches no
route. That lowest level depends on who asks: a hosted Node requires its own level of the iPhone and Mac apps, which
ship with the managed tier, and one level below of every other client (Android, Windows, agents); a self-hosted Node
serves one level below its own to everyone. `/v1/capabilities` reports `protocol {level, minimum}` for the client that
asked.

**Which routes.** All of them but the probes (`/healthz`, `/readyz`). On the signed routes (the client API, the trust
routes `/v1/trust/…` and `/v1/node/descriptor`, the Central link routes and the erase authorization) the handshake
is read after the session is authenticated, so a request that is not a member device's is refused as that, and learns
nothing of the Node's level. On the routes served before authentication (`/v1/bootstrap/enrollment-presentation`,
`/v1/bootstrap/genesis`, `/v1/join/requests…`, `/v1/recovery/chain` and `/v1/recovery/use`) it is read first, in front
of their limiters and credential checks: a client the Node does not serve is told to update whatever it presented,
so the answer says nothing of a credential or of the Node's setup, and spends none of a source's failure budget.

**What a client does.** A Node at its own level or above is used; a Node above decides for itself whether it still
serves this client. A Node one level below is used on the client's path for that level. A Node two levels below is
"Update your Sync Node"; a Node that sends no `Plainpost-Node` predates the handshake and is level 0. An answer the
client cannot decode, from a Node above its level, is one a newer client reads: "Update Plainpost", never
"unavailable" and never a reason to fall back to Direct.

**What the device keeps.** A probe answered `client_update_required`, or one whose answer from a Node above the
client's level it cannot decode, puts the Node client in `appUpdateRequired` (the core-api Node client status, the core
store's `node_client_status`, schema 25). The accounts stay with the Node; the apps' status line says "Update
Plainpost" and offers no retry until the app is updated.

## Forward-compatible reading

The Node writes every family strictly, and its decoders stay strict. Apps from
October 2026 read the Node's read-only answers that a newer Node is expected to
grow forward-compatibly, so a Node update never leaves an older app unable to
read its Node:

| Family | Read forward-compatibly |
| --- | --- |
| `node-sync.problem.v1` | members set aside; `minimumProtocol` read when present; an unknown `category` reads as unknown, mapped by status code (401/403 unauthorized, 409 conflict, 5xx unavailable, otherwise an unknown problem that is never retried); an unknown `reason` reads as unknown |
| `node-sync.status-result.v1` | members set aside; any identifier `state`, which is not ready unless `ready` |
| `node-sync.mutation-result.v1` | members set aside; any identifier `state`, treated like `delivery_uncertain`: it may have taken effect and is never resent on its own |
| `node-sync.capabilities.v1` | members set aside; `protocol` `{level, minimum}` (node-sync.schema.json `nodeProtocol`) is read when present, its unknown members set aside |
| `node-sync.mail-capabilities.v1`, `node-sync.google-provider-capabilities.v1`, `node-sync.provider-import-result.v1` | members set aside |
| `node-sync.mail-accounts-result.v1` | members set aside; an unknown account `state` reads as unknown for that account only |
| `node-sync.search-settings.v1` | members set aside; `override` stays one of `inherit`, `on`, `off` |
| `node-sync.device-activity.v1` | members set aside; `deviceID` and `lastSeenDay` stay strict |

"Set aside" is narrow. The bytes must still be canonical (sorted keys, no
duplicates, no insignificant whitespace), every member the app knows must be
present and valid exactly as in the strict codec (an explicit null for a
member the strict form omits is still rejected), and only members whose names
the family doesn't use anywhere are ignored. The `kind`, including its version,
is never relaxed.

Everything else stays strict on both sides, deliberately:

- `node-sync.operation.v2` and `node-sync.mutation-request.v1`: the signature
  transcript and the session's exact replay depend on byte-identical canonical
  bytes.
- `node-sync.notification-recipient-request.v1` carries a device signature.
- Snapshot, delta (except a mail delta page's changes of an unknown kind,
  which are skipped: `mail-mode.md`, "Extension point"), search (`node-sync.search-page.v2`; the Node no longer
  serves `node-sync.search-request.v1`), message, attachment, mirror-coordinate and
  mailbox-assignment pages, draft state, provider removal and backup/erase
  results: the app stores or acts on what they carry, so a Node that changes
  them must version the family rather than have an older app guess.
  `node-sync.search-page.v2` is the retired v1 page plus a required boolean `bodySearched`
  and a required array `owners`: `owners[i]` is the logical mailbox (mail
  account) `messages[i]` belongs to, one per message, so a client files each
  hit under its own account without looking it up in every searched one.
  A result is a cursor chain: a client AND-s `bodySearched` over every page
  of the chain and reports bodies as searched only when every page said
  true. The Node keeps it false for the rest of a chain once one page was
  false. A v2 cursor pages through one provider answer: when a mail
  account's provider answers differently on a later page (it answers now,
  stops answering, or its own index caught up), that page is 409
  `stale_cursor`, and the client starts the search again from the first
  page. A chain therefore never skips or repeats a provider hit. Its last
  page (no `nextCursor`) is the end of the results for that answer, and
  when `bodySearched` is false some mail account didn't answer, so
  searching again later may find more. Resending the previous cursor
  retries that page: the same answer gives the same page, and a changed
  one gives 409.
  `bodySearched: true` covers the bodies the Node holds or the provider
  searched. Bodies that were never downloaded, or were too large to keep,
  aren't covered by the server index.
- Every request family the app writes, `node-sync.search-request.v2`
  included (exactly v1's members; `POST /v1/search` dispatches on its kind,
  and a Node without `provider_search.v1` answers it 400 `invalid_request`).

`fixtures/protocol-v1.json` (`readerVectors`), `fixtures/platform-v1.json`
and `fixtures/mail-mode-v1.json` pin both answers: `expect` is the strict
codec's, and `reader`, where present, is the app's.

**Unknown change kinds.** A mail delta page (`node-sync.mail-delta-page.v1`) is read strictly, with one exception: a
change whose `kind` the reader does not know is left out, and the page's cursor still moves, so a device goes past a
change it cannot apply instead of failing on the same page for ever. The item must be an object that names a `kind`
(a lower-case name); an unknown member of the page, or a known kind with a member out of place, is still refused. The
writer's side of the rule: a new change kind is only ever sent beside the changes that keep mailbox truth right for a
reader that skips it, never in place of them. `mailDeltaPage.reader.*` and `mailDeltaPage.readerRejects.*` in
`fixtures/mail-mode-v1.json` pin it.

## Signed mutation operation

node-sync.operation.v2 is the semantic, source-neutral operation carried as
raw-base64url canonicalOperation by node-sync.mutation-request.v1.
MutationRequest.CanonicalOperation is the exact canonical byte sequence that
the HTTP adapter will pass to mutation.Service.Apply; neither codec normalizes
it. Before any future key lookup or cryptographic verification, decoders
re-encode both the signed envelope and its unsigned form byte for byte and
reject a mismatch.

The signed object has canonical lowercase UUID accountID, clientID, and nodeID;
nonzero canonical-decimal trustEpoch and authorityEpoch; a nonzero exact
32-byte logicalMailboxID in canonical raw-base64url; idempotencyKey, UTC
whole-second issuedAt, an actor, exactly one operation variant, and a
raw-base64url 64-byte P-256 signature. The final signed envelope is at most 256 KiB, the
existing mutation-service ceiling. Inline RFC5322 draft content is at most
180 KiB (184320 decoded bytes, Markdown source included), leaving bounded
metadata and the outer raw-base64url JSON body safely below the 1 MiB HTTP
limit. A larger draft (up to 35 MiB, 36700160 bytes) is never inlined: it is
sent as a draft upload (below) and the signed save_draft carries only its
SHA-256 and size.

The signature transcript is exactly:

1. u32be(len(Plainpost.NodeSyncOperation.v2)) then Plainpost.NodeSyncOperation.v2
2. u32be(2) then u16be(1)
3. u32be(len(unsignedOperation)) then unsignedOperation

unsignedOperation is a separately validated value with no signature field;
the signed value attaches exactly 64 signature bytes after its canonical bytes
are frozen. The shared mutation vector (`fixtures/mutation-v2.json`) pins every
signed variant envelope and their unsigned transcripts for both Go and Swift.

The actor (team-foundations design 2.7) is `{origin, runID?, surface?}`:
origin `human` (the person's own change), `agent` (an agent run, which runID
names) or `rule` (a rule the device ran). runID is required for agent and
absent for human; surface is a lowercase token naming where the change came
from (ui, shortcut, agent_chat, mcp, cli, local_api, rule, or a later one).
The principal and the person are never in the body: the Node takes them from
the verified request and the trust chain, and refuses `unauthorized` an origin
that principal may not claim. A device may sign human, agent or rule; an agent
grant's requests are always origin agent. node-sync.operation.v1 is gone (the
cutover's clean break): its bytes are `invalid_request`.

Every operation the Node accepts lands in the tenant's append-only activity log
once it ends: one activity.v1 entry (`activityEntry` in node-sync.schema.json,
`fixtures/activity-v1.json`) per object it changed, with the actor, the action
and the result, never content. The log keeps 400 days and is erased with the
tenant.

Allowed variants are closed: save_draft (draftID, zero-allowed
expectedRevision, and either raw-base64url RFC5322 plus exact decoded byte
count, or rfc5322Digest, the raw-base64url SHA-256 of the exact content, plus
its byte count rfc5322Bytes; never both);
delete_draft and send (draftID plus nonzero expected revision); set_labels
(nonempty sorted byte-unique message IDs, sorted byte-unique disjoint
add/remove labels, and at least one change); set_read and set_flagged
(nonempty sorted byte-unique message IDs plus a boolean); move (nonempty
sorted byte-unique message IDs plus destinationMailboxPath); archive; and
delete (nonempty sorted byte-unique message IDs).

A move names its destination by the mailboxPath that mirror coordinates
publish for the same logical mailbox. The Node resolves it only against its
own active mailboxes of that logical mailbox at the writer epoch; an unknown
or inactive path is not found, and the signed path is never passed on to the
provider. A Node older than these variants answers them invalid_request
before any provider effect; clients show that as an outdated Sync Node.
Discovery may return its bounded safe providerIdentity, but no provider raw ID,
verifier result, token, or secret appears in this protocol.

## Draft uploads

A Node that lists `draft_uploads.v1` in `/v1/capabilities` accepts drafts up
to 35 MiB. The client sends the exact RFC5322 bytes in 512 KiB (524288-byte)
chunks, then signs a save_draft naming them by `rfc5322Digest` and
`rfc5322Bytes` (Markdown source inline, at most 96 KiB). Uploads belong to the
account, are keyed by (digest, totalBytes) and last 24 hours.

- `POST /v1/draft-uploads/read` `node-sync.draft-upload-read-request.v1`
  `{digest, kind, totalBytes}` and `POST /v1/draft-uploads/chunk`
  `node-sync.draft-upload-chunk.v1` `{chunk, chunkBytes, digest, kind, offset,
  totalBytes}` both answer 200 `node-sync.draft-upload.v1`
  `{digest, kind, receivedBytes, totalBytes}`. `receivedBytes` is the
  contiguous received prefix; it equals `totalBytes` only once every byte is
  present and its SHA-256 verified. An unknown upload reads as 0.
- `offset` is a multiple of 524288 and below `totalBytes`; `chunkBytes` is
  524288 except for the last chunk, which ends at `totalBytes`. Anything else
  is 400 `invalid_request`.
- Chunks may arrive in any order. Re-sending a stored chunk with the same bytes
  succeeds; different bytes at a stored offset are 409 `conflict` with reason
  `draft_upload_chunk_conflict`. When the last missing chunk arrives and the
  content does not hash to `digest`, the upload is deleted and the answer is
  409 `conflict` with reason `draft_upload_digest_mismatch` (start again). An
  account's unexpired uploads declare at most 160 MiB; a new upload beyond
  that, once uploads a stored draft already holds are evicted, is 409
  `conflict` with reason `draft_upload_quota`. Any other 409 on these routes
  carries no reason.
- An upload is deleted as soon as a save of its bytes is stored on the Node (a
  replay of that save reads the stored draft), so editing a large draft again
  and again does not fill the bound. Completing an upload and reading it (by
  the read route or a save naming it) each move its expiry to 24 hours from
  then, so a resumed upload outlives the save that uses it.
- A save_draft naming an upload the Node does not have complete (nor a stored
  draft with that digest and size) settles as a terminal `conflicted` result.
- A signed mutation runs to its end on the Node, not inside its request: the
  device hanging up does not stop it. `POST /v1/mutations` answers within about
  4 seconds with the result, `recorded` when the run has none yet but its
  receipt is durable, or `pending` when nothing is recorded yet. `recorded` is
  given only to a client whose `Plainpost-Features` names `mutation_recorded.v1`
  (the version handshake; it was the `Plainpost-Mutation-Answers` header); any
  other client is answered `pending` instead and replays, which joins the run
  or reads its result from the journal. A `recorded`
  mutation is the Node's to finish: it drives it to its end itself, after the
  mailbox's earlier changes and after a restart, so the device need not
  replay it (a replay reads the result, waiting up to the same 4 seconds). A
  `pending` one promises nothing: the device replays the exact bytes. A large
  save_draft is therefore usually answered `recorded` while the Node files it
  in the provider's Drafts. Its revisions are
  unchanged: while filing, `GET /v1/drafts/{id}` reports `append_pending` at
  expectedRevision + 1; `applied` means filed, at expectedRevision + 2 (a save
  that replaced a draft already in Drafts is applied once the old copy is
  removed, which moves it to expectedRevision + 3). A scheduled_send payload
  pins the content its device saved with `draft_digest` (SHA-256 of the saved
  RFC 5322 bytes, base64url) and `draft_revision` (expectedRevision + 2): the
  job refuses different content ("changed on another device"), waits while
  the draft is still below expectedRevision + 1, and ignores the Node's own
  revision moves.
- A send naming expectedRevision + 2 while the save that produces it is still
  filing (or being reconciled after a restart) answers `pending` with nothing
  recorded and is sent by a replay once the save is applied; if the save ends
  any other way the send is `conflicted`, as before. A scheduled send due
  while its draft is filing waits for it without spending attempts, for up to
  30 minutes past its time.
- A held draft whose bytes and source exceed 180 KiB reads back without
  `rfc5322`, with `rfc5322Digest` and `rfc5322Bytes`; the client reads the
  bytes with `POST /v1/held-drafts/chunk`
  `node-sync.held-draft-chunk-request.v1` `{draftID, kind, logicalMailboxID,
  offset, revision}` → `node-sync.held-draft-chunk.v1`
  `{chunk, chunkBytes, kind, offset}` (min(524288, total − offset) bytes). A
  draft that is no longer held, or whose revision moved on, is 404
  `conflict`, as for the read.
- These routes need ClientAPI admission, not mutation admission. A Node
  without them answers 404 `invalid_request`; it answers a referenced
  save_draft 400 `invalid_request`.

## Canonical JSON

All top-level families are closed kind-versioned objects, including
path/query-bound semantic request families. UTF-8 object keys sort
lexicographically by UTF-8 bytes. Strings use minimal RFC 8259 escaping:
slash, <, >, &, and non-ASCII stay literal, except U+2028 and U+2029 which
are always lower-case \u2028 and \u2029. There is no Unicode normalization.
Collection sorting and uniqueness compare raw UTF-8 bytes, so canonically
equivalent strings remain distinct. Timestamps are UTC YYYY-MM-DDTHH:MM:SSZ,
years 0001 through 9999.

x-plainpost-maxUtf8Bytes is a local JSON Schema keyword. The repository's Ajv
fixture workflow validates it separately from standard maxLength, so multi-byte
input cannot widen any byte ceiling.

Every top-level canonical node-sync-v1 JSON family is at most 1,048,576
encoded bytes. Decoders reject oversized raw data before parsing, and encoders
reject oversized canonical output before it can reach the bounded Node
transport. This aggregate envelope bound does not narrow individual durable
mail-field vocabulary; signed operations retain their stricter 256 KiB bound.

Search query is a required, nonempty mail/search value of at most 4096 UTF-8
bytes and rejects every Unicode control (Cc) scalar. Message `inReplyTo` and
`references` entries are nonempty, NUL-free UTF-8 RFC message references of at
most 998 bytes, not generic 512-byte identifiers. Page limits remain `1...200`,
cursors remain at most 4096 bytes, and every mutation identifier array is at
most 200 items. A nonempty delta `after` is always a Node-issued authenticated
opaque cursor; an empty `after` bootstraps the current delta tail and returns a
new opaque tail cursor for the next poll. Decimal revisions are response facts,
never delta request baselines.
