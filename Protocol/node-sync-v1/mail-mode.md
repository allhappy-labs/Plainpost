# node-sync-v1 mail mode

Mail mode lets one Plainpost account hold several provider accounts on a Sync
Node. It is additive. `node-sync.schema.json`, `protocol-v1.json` and every
existing family stay unchanged, so deployed decoders keep working:

- The legacy routes project the primary account. These are `/v1/snapshot`,
  `/v1/deltas`, `/v1/search` with an empty mailbox filter,
  `GET /v1/mailboxes/assignments` and `/v1/status`.
- `/v1/status` keeps its frozen shape. Per-account status is available only
  through `GET /v1/mail/accounts`.

The closed wire shapes are in `node-sync-mail-mode.schema.json`.
`fixtures/mail-mode-v1.json` pins them for both codecs. Regenerate the fixture
with `Scripts/generate-mail-mode-contract-vectors.py`, and use `--check` to fail
on drift. The Go Node embeds an exact copy of the schema as
`internal/node/clientapi/mail_mode_schema.json`, and a test fails if the copy
drifts. The Node validates every mail-mode family it decodes or emits against
that copy.

## Routes

All routes sit inside the authenticated private Node handler. The Plainpost
account always comes from the verified session principal, never from JSON.

| Route | Method and request family | Result family |
|---|---|---|
| `/v1/mail/capabilities` | GET, empty body | `node-sync.mail-capabilities.v1` |
| `/v1/mail/accounts` | GET, empty body | `node-sync.mail-accounts-result.v1` |
| `/v1/mail/snapshot` | POST `node-sync.account-snapshot-request.v1` | existing `node-sync.snapshot-page.v1`: messages of that account only, and the cursor is bound to the account. A continuation is `stale_cursor` when the account's scope changed, not when the projection head moved: the pages are ordered by received time and ID, and the client replays the deltas from the cursor it took before the first page (`waitingAccounts` below), so a commit between two pages is delivered there. The legacy `/v1/snapshot` stays bound to the head. |
| `/v1/mail/mailbox-page` | POST `node-sync.mailbox-page-request.v1`, only on a Node whose `/v1/capabilities` lists `mail_mailbox_pages.v1` | existing `node-sync.snapshot-page.v1`: one provider mailbox's messages, newest received first, below a device's edge or after a continuation (see "Mailbox pages") |
| `/v1/mail/view-page` | POST `node-sync.view-page-request.v1`, only on a Node whose `/v1/capabilities` lists `mail_view_pages.v1` | existing `node-sync.snapshot-page.v1`: one provider account's messages that match a view's filter (flagged, unseen in one mailbox, or of some threads), newest received first, below a device's edge or after a continuation (see "View pages") |
| `/v1/mail/deltas` | POST existing `node-sync.delta-request.v1` | `node-sync.mail-delta-page.v1`: changes of every ready account, each carrying `logicalMailboxID`, plus the accounts still waiting for their first import |
| `/v1/mail/providers/google/import` | POST `node-sync.google-token-import-request.v1` | `node-sync.provider-import-result.v1` |
| `/v1/mail/providers/google/capabilities` | GET, empty body | `node-sync.google-provider-capabilities.v1` |
| `/v1/mail/providers/google/authorize` | POST `node-sync.google-authorize-request.v1` | `node-sync.provider-import-result.v1` |
| `/v1/mail/providers/imap/import` | POST `node-sync.imap-provider-import-request.v1` | `node-sync.provider-import-result.v1` |
| `/v1/mail/providers/gmail/password-import` | POST `node-sync.gmail-password-import-request.v1` | `node-sync.provider-import-result.v1` |
| `/v1/mail/providers/microsoft/capabilities` | GET, empty body | `node-sync.microsoft-provider-capabilities.v1` |
| `/v1/mail/providers/microsoft/authorize` | POST `node-sync.microsoft-authorize-request.v1` | `node-sync.provider-import-result.v1` |
| `/v1/mail/providers/remove` | POST `node-sync.provider-remove-request.v1` | `node-sync.provider-remove-result.v1` |
| `/v1/mail/mirror/coordinates` | POST `node-sync.mirror-coordinates-request.v1` | `node-sync.mirror-coordinates-result.v1` |
| `/v1/mail/messages/<logicalMailboxID>/<messageID>` | GET, empty body | existing `node-sync.message-result.v1`, only for a message of that logical mailbox (see "Scoped reads") |
| `/v1/mail/attachments/<logicalMailboxID>/<attachmentID>` | GET, empty body, no `Range` | the legacy attachment byte stream, only for an attachment of that logical mailbox (see "Scoped reads") |

Compatibility:

- A Node without mail mode answers `GET /v1/mail/capabilities` with 404.
  Clients map that to "update required".
- Transport, authentication and undecodable responses mean only "unavailable".
- Reads retry like the legacy read routes.
- The import (Google, IMAP, Gmail app password), authorize and remove routes are dispatched exactly once, so a
  secret-bearing body is never replayed automatically under new request
  signing.

### Google authorization

Every Node refuses the Gmail OAuth routes (`google/import`, `google/authorize`,
`google/capabilities`, the legacy `/v1/providers/google` and
`PUT /v1/mailboxes/assignments`) with `403 invalid_request`, reason
`provider_method_unavailable`, and reports `googleImport` false: Gmail mail
signs in with an app password ("Gmail app password" below), self-hosted as
hosted, and Google sign-in is only for Google Calendar (issue #50). Gmail
accounts a Node already holds with Google sign-in keep syncing and switch to an
app password in place. The routes are described as they behave on a Node that
serves them, which no release configuration does.

`POST /v1/mail/providers/google/authorize` moves a Gmail account to the Node
with the Node's own Google authorization, so no refresh token leaves a device.
The client runs a PKCE sign-in against the Node's Desktop-app OAuth client,
whose ID the calendar Google availability already advertises, with an RFC 8252
loopback redirect. It sends `{authorizationCode, codeVerifier,
expectedProviderIdentity, logicalMailboxID, redirectURI}`:

- `redirectURI` is exactly the one sent to Google: `http://127.0.0.1:<port>/<path>`
  or `http://[::1]:<port>/<path>`, a canonical port from 1024 to 65535 and a path of
  unreserved characters and slashes. The app uses `/oauth/mail/google`.
- `codeVerifier` is 43 to 128 RFC 7636 unreserved characters.
- `authorizationCode` is 1 to 4096 bytes without CR, LF or NUL.

The Node redeems the code with its Desktop-app client secret and then imports
the account exactly like `google/import`. It requires the
`https://mail.google.com/` scope and an offline grant, checks that the Gmail
profile is `expectedProviderIdentity`, discovers the mailboxes, seals the
refresh token and answers `node-sync.provider-import-result.v1`. Conflicts are
settled before the code is redeemed, so a refused request does not spend it.

A code is redeemable once. For ten minutes after a successful redemption, the
same Node process answers an exact repeat of the request with the same result,
as long as the credential it sealed is still the account's. Any other repeat
reaches Google, which refuses the spent code. Outcomes:

- `403 unauthorized`: sign in again. The code was spent, expired or refused,
  the grant lacks the mail scope or an offline refresh token, or it belongs to
  another Google account.
- `409 conflict`: the identity belongs to another logical mailbox, or the
  logical mailbox belongs to another identity.
- `503 unavailable`: the Node lacks its Desktop-app client or secret, or Google
  is temporarily unreachable.

`node-sync.mail-capabilities.v1` carries an optional `mailboxLimit`, an
integer from 1 to 200: the most provider accounts the tenant may hold
(`PLAINPOST_NODE_MAILBOXES_PER_TENANT`, or on a hosted cell the tenant's own
lower limit, `node-admin.tenant-limits.v1`). It is omitted when the Node sets no
cap, which is the default. An import, Google assignment or generic session
that would add an account past it answers `409 conflict` with the reason
`mailbox_limit_reached` (`errors.md`), and the app names the number. A new
credential for an account already on the Node is never counted, and accounts
above a lowered cap keep running.

`GET /v1/mail/providers/google/capabilities` answers `{googleAuthorize, kind}`.
`googleAuthorize` is true only when the Desktop-app client and its readable
secret are configured, which is the same condition under which the calendar
Google availability advertises the client ID. It is a family of its own
because `node-sync.mail-capabilities.v1` is closed and app releases before
October 2026 reject unknown members. A Node that predates the route answers
404, which clients read as "unavailable".

Apps from October 2026 read `mail-capabilities`, `google-provider-capabilities`,
`mail-accounts-result` and `provider-import-result` forward-compatibly (see
"Forward-compatible reading" in `errors.md`): a member they don't know is set
aside, and an account `state` they don't know reads as a problem with the
account, never as ready, without hiding the other accounts. The Node still
writes and reads these families strictly. `fixtures/mail-mode-v1.json` pins
both answers: `expect` is the strict one, and `reader`, where present, is the
app's.

### Microsoft accounts

Outlook.com and Microsoft 365 accounts sync over IMAP with XOAUTH2 and send
through Microsoft Graph (`/me/sendMail`), falling back to SMTP with XOAUTH2 for a
message too large for Graph or an account Graph will not send for. Every Node serves these routes and lists `microsoft_oauth.v1` in
`GET /v1/capabilities`. An account is `generic` on every wire; the app knows it
is Outlook from its own account.

`GET /v1/mail/providers/microsoft/capabilities` answers `{authorize, clientID?,
kind, scopes}`. `authorize` is true only when the Node has its own Microsoft
client (`PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID`), and `clientID` is then that
client. A self-hosted Node without one answers `false`, never an error, so the
app can explain it. `scopes` is what the app asks consent for, exactly this list
sorted: `https://graph.microsoft.com/Mail.Send`,
`https://graph.microsoft.com/User.Read`,
`https://outlook.office.com/IMAP.AccessAsUser.All`,
`https://outlook.office.com/SMTP.Send`, `offline_access`. The Node's token calls each name one
resource: the two Outlook scopes for IMAP and SMTP, the two Graph scopes for Graph.

`POST /v1/mail/providers/microsoft/authorize` takes `{authorizationCode,
codeVerifier, expectedProviderIdentity, kind, logicalMailboxID, redirectURI}`
from a PKCE sign-in against that client. The Node redeems the code, so tokens and
any client secret never reach a device.

- `redirectURI` is exactly `http://127.0.0.1:<port>/oauth/mail/microsoft` (Mac) or
  `msauth.<scheme>://auth` (iPhone: `msauth.` and a lower-case scheme of letters,
  digits, `+`, `.` and `-` starting with a letter, 128 characters at most in all,
  then `://auth`; the app uses `msauth.com.marynavdovenko.plainpost.ios://auth`).
- `expectedProviderIdentity` is the address the app expects. Graph `/me` (its
  `mail`, else its `userPrincipalName`) must name it, compared without case, and
  the IMAP login names it too. A sign-in for another account is
  `409 conflict` with reason `provider_sign_in_mismatch`, and nothing is stored.
  The same answer means the address is on this Node with a password. A Graph
  grant without `User.Read` is `provider_authentication`.
- Discovery uses the mailboxes' flags and then Exchange's folder names. Sending is
  proven before anything is stored: by a Graph grant with `Mail.Send`, else by an
  SMTP login, so an account with SMTP AUTH turned off can still move. Without
  `Mail.Send`, a login refused by SMTP is `provider_authentication`.
- An exact repeat within 10 minutes answers the same outcome without spending the
  code again; any other repeat is `provider_authentication`.

### Gmail app password

`POST /v1/mail/providers/gmail/password-import` moves a Gmail or Google
Workspace account to the Node with a Google app password. Every Node serves
it, self-hosted or hosted, and lists
`gmail_app_password.v1` in `GET /v1/capabilities`; an app offers it only
when that string is listed. The client sends `{expectedProviderIdentity,
logicalMailboxID, password, roles}`:

- `password` is the 16 lower-case letters Google shows. The app removes the
  spaces; the Node also accepts them anywhere and strips them (at most 64
  bytes).
- `roles` names the inbox, sent, drafts and trash paths, and optionally an
  archive path (All Mail). Each must be the mailbox Gmail flags for that
  role.
- `expectedProviderIdentity` is any address whose IMAP login on
  `imap.gmail.com` succeeds: `@gmail.com`, `@googlemail.com` or a Workspace
  domain. The login is the only proof of the identity.

The Node signs in with `LOGIN` on `imap.gmail.com:993` and `AUTH PLAIN` on
`smtp.gmail.com:587` (STARTTLS), discovers the mailboxes, seals the password
in its secret store and answers `node-sync.provider-import-result.v1`. The
account stays provider kind `gmail`, so Gmail labels, threads and trash work
as they do for an OAuth Gmail account. Outcomes:

- `400 invalid_request`: the body or the password is malformed. Nothing
  reached Google.
- `403 unauthorized` with reason `provider_authentication`: Google didn't
  accept the password.
- `200` with state `replaced` for a Gmail account already on this logical
  mailbox signed in with Google OAuth: it switches to the app password in
  place, keeping its mail and Node state, as a new credential for the same
  identity does. The required role paths must still be the stored ones. The
  Node forgets the account's Google token without revoking it at Google.
- `409 conflict` with reason `provider_sign_in_mismatch`: the Gmail account
  is already on the Node signed in with Google OAuth on another logical
  mailbox. Remove it, then add it again. Google import and authorize answer
  the same for an account added with an app password, on any logical mailbox:
  an app password never becomes Google sign-in in place.
- `409 conflict` without a reason: a role path isn't the mailbox Gmail flags
  for it, the identity belongs to another logical mailbox, or the logical
  mailbox holds another identity.
- Gmail addresses are compared canonically for these conflicts: lower case,
  dots and `+tag` dropped from the local part, `googlemail.com` read as
  `gmail.com`. The Node still signs in with the address as typed.
- `503 unavailable`: Gmail is unreachable.

### Mailbox pages

`POST /v1/mail/mailbox-page` lets a device that keeps only a window of an account's mail load a folder's older mail
as the user scrolls, one page at a time, without the account snapshot's walk through every folder (design
`docs/plans/2026-12-02-scroll-past-window-design.md`). A Node lists `mail_mailbox_pages.v1` in `/v1/capabilities`
when it serves it; an older Node answers `404 invalid_request` like any unknown `/v1/mail/` route. Only the Go core
sends it (the apps page through the core), so the Swift codec has no reader for the request.

The request is `{after?, before?, kind, limit, logicalMailboxID, mailboxPath}`:

- `mailboxPath` names the provider mailbox exactly as mirror coordinates and unread counts do, except that `INBOX`
  is case-insensitive (RFC 3501 §5.1): `INBOX` in any case names the account's Inbox however the provider spells it
  (`Inbox`), and a cursor continues under the spelling the request used. `limit` is `1`...`200`.
- With neither bound, the page is the mailbox's newest. `before` `{messageID, receivedAt}` is a device's edge: the
  page starts strictly below it in the page order. `receivedAt` is compared at the wire's whole second (the wire
  carries it to the second): a message of an earlier second, or of the same second with a greater message ID, is
  below. The message need not be in the mailbox; it is a position. `after` continues from a page's `nextCursor`.
  `after` and `before` never come together.
- The page is the messages with an active membership in that mailbox at its current epoch, each once however many
  times the provider lists it, without provider-confirmed tombstones: the account snapshot's messages, of one
  folder, in its order (received time newest first, then message ID) and with its byte cap.
- The cursor is bound to the Plainpost account, the logical mailbox, the mailbox path and the limit, and to the
  mailbox's epoch, the account's incarnation (removed and added again) and the restore generation. A UIDVALIDITY
  change of that mailbox, its removal, or a cursor sent with another mailbox, account or limit is `stale_cursor`:
  the device starts again from its edge. A commit elsewhere, new mail in the mailbox included, does not stale it:
  the order below the cursor does not move, and the device receives new mail through its deltas.
- A logical mailbox the principal's account does not have is `unauthorized`, as on `/v1/mail/snapshot`. A mailbox
  the account does not have (unknown, removed, retired, or one the provider kind leaves out) is an empty page
  without a cursor. A mailbox whose own first import is incomplete, or an account whose first import is, is
  `unavailable`.
- The Node reads the mailbox's memberships first, so a page costs the folder's size, not the account's.

`fixtures/mailbox-page-request-v1.json` (generated with `mail-mode-v1.json`) pins the request codec for the Node's
and the core's Go codecs; `fixtures/mailbox-page-v1.json` pins the behaviour (cases with steps), read against a live
Node projection.

### View pages

`POST /v1/mail/view-page` lets a device page the lists that are views of an account's mail rather than one folder
(Starred, Muted, a list's Unread only) past its window, as mailbox pages do for folders (design
`docs/plans/2026-12-02-scroll-past-window-design.md`, "Device views page too"). A Node lists `mail_view_pages.v1` in
`/v1/capabilities` when it serves it; an older Node answers `404 invalid_request`. A new route rather than a member on
`mailbox-page`, so an older Node and an older core keep working. Only the Go core sends it.

The request is `{after?, before?, filter, kind, limit, logicalMailboxID}`:

- `filter` is `{kind: "flagged"}`, `{kind: "unseen", mailboxPath}` or `{kind: "thread", roots}`, and names nothing
  else. A message is listed when it has an active membership (in a provider mailbox the account snapshot serves, at
  its current epoch) and:
  - `flagged`: any of its active memberships is flagged.
  - `unseen`: its active membership in `mailboxPath` is neither seen nor deleted (the unread counts' rule).
    `mailboxPath` is the mailbox page's: `INBOX` in any case names the account's Inbox however the provider spells it.
    A mailbox the account does not have is an empty page without a cursor; one still importing is `unavailable`.
  - `thread`: its Message-ID, an In-Reply-To entry or a References entry, normalized, is one of `roots`. Normalized is
    trimmed of ASCII spaces and tabs, without every enclosing pair of angle brackets (trimming again inside each), and
    with ASCII letters lowercased (no other letter folds). `roots` are 1...256 such IDs, already normalized, sorted by
    UTF-8 bytes and unique: the Node compares exactly, never by substring.
- `limit`, `before` and `after` are the mailbox page's, and so are the order (received time newest first, then
  message ID), each message once, provider-confirmed tombstones left out, and the byte cap.
- The cursor is bound to the Plainpost account, the logical mailbox, the filter (kind, mailbox path and roots) and the
  limit, and to the account's scope as the account snapshot binds it: every served mailbox and its epoch, the
  account's incarnation and the restore generation. A mailbox added or removed, a UIDVALIDITY change of any of them,
  or a cursor sent with another filter, account or limit is `stale_cursor`: the device starts again from its edge. New
  mail does not stale it.
- A logical mailbox the principal's account does not have is `unauthorized`; an account whose first import is
  incomplete is `unavailable`.
- Cost: flagged reads the account's memberships and unseen the mailbox's unread ones first, never the account's
  messages by date. No index serves a normalized Message-ID, so a thread page reads every message of the account
  below its position (a cheap test of each stored ID first).

`fixtures/view-page-request-v1.json` (generated with `mail-mode-v1.json`) pins the request codec for the Node's and
the core's Go codecs; `fixtures/view-page-v1.json` pins the behaviour, read against a live Node projection.

### Scoped reads

`GET /v1/messages/<messageID>` and `GET /v1/attachments/<attachmentID>` are
unchanged. They still serve a message or attachment of any provider account
of the Plainpost account, for older clients. A client bound to one provider
account cannot check that itself, because `node-sync.message-result.v1` does
not carry a logical mailbox. It uses the two scoped routes instead:

- `<logicalMailboxID>` is the canonical raw base64url of the 32 nonzero bytes,
  like every mail-mode logical mailbox ID. `<messageID>` is encoded exactly as
  in the legacy message route, and `<attachmentID>` is the opaque attachment
  ID from a message result. A non-canonical segment is `400 invalid_request`.
  Any path under `/v1/mail/messages/` or `/v1/mail/attachments/` that is not
  exactly those two non-empty segments is `404 invalid_request`. There is no
  query parameter.
- A message belongs to the logical mailbox that owns its attachments. The
  scoped message route answers only for that logical mailbox, with the same
  bytes as the legacy route. It issues attachment IDs only after that check.
  An attachment ID is bound to the logical mailbox it was issued for. The
  scoped attachment route opens it only through that logical mailbox, and it
  checks this before it fetches or reads any attachment bytes.
- A message or attachment of another logical mailbox answers `404 conflict`.
  So does an unknown message or attachment ID, and a logical mailbox the
  principal's account does not have. A foreign object and an unknown one get
  the same status and body, so a client cannot tell them apart from the
  response alone; timing can still differ between them, exactly like a
  missing message or attachment on the legacy routes. A foreign message whose
  owner account is still completing its baseline import can answer
  `503 unavailable` instead, because the Node checks that owner account's
  availability before it checks whether the message belongs to the requested
  scope.
- The scope defends against a client mistake, such as a stale or
  mismatched logical mailbox in a local cache. It is not a boundary the
  authenticated principal is confined to: the same principal can always read
  any of its provider accounts through the account-wide legacy routes
  (`GET /v1/messages/<messageID>`, `GET /v1/attachments/<attachmentID>`).
- Method, body, `Range`, admission and problem rules are those of the legacy
  routes, and reads retry like the legacy read routes. A Node without the
  scoped routes answers `404 invalid_request`, the same as any other unknown
  route under `/v1/mail/`; a scoped not-found on a Node that does serve them
  is `404 conflict` instead, as above. A Node that has the scoped routes but
  cannot serve them answers `503 unavailable`, and it never falls back to an
  account-wide read.
- The routes log nothing on success and never log an ID.

## Canonical form

Mail mode uses the node-sync-v1 canonical JSON rules in `errors.md`:

- Keys sort by UTF-8 bytes and strings use minimal escaping.
- Every family has a `kind` discriminator.
- Unknown, duplicate and missing members are rejected, and so are
  non-canonical bytes. Decoders re-encode and compare bytes, so accepted input
  is always canonical.
- Each family is at most 1,048,576 bytes.
- 32-byte IDs are canonical raw base64url of nonzero bytes.
- Every string rejects NUL.

## Field rules

| Field | Rule |
|---|---|
| `version` (capabilities) | Exactly `"1"`. Decoders reject every other value, so the native value has no version member. |
| `providerIdentity`, `expectedProviderIdentity` | Lower-case ASCII dot-atom addr-spec of 3...320 bytes. It has exactly one `@`, a non-empty local part of lower-case letters, digits, dots and RFC 5322 atext symbols, and a non-empty domain of lower-case letters, digits, dots and hyphens. The schema pattern is authoritative. |
| `providerKind` | `gmail` or `generic`. |
| `state` (account) | `ready`, `degraded` or `authentication_required`. One account's state never depends on another's: a blocked or failing mailbox degrades only its own account. An account is `authentication_required` when the provider refused its credential (an import with the same `logicalMailboxID` and a new credential replaces it and clears the state), and `degraded` while one of its mailboxes is blocked otherwise, after two consecutive failed attempts to reach its provider (about two minutes when the server is unreachable), or once a failure that is not retried soon was recorded; the next successful sync makes it `ready` again. |
| `reason` (account) | Optional, omitted when absent, never null. Present on a `degraded` or `authentication_required` account when the Node knows why, in the problem reason vocabulary of [errors.md](errors.md#problem-reasons). The vocabulary grows (the schema marks it forward-compatible): a reader that doesn't know a reason reads it as unknown and keeps the account. `credential_subject_left` (team tenants): the person who imported the mailbox's credential left the team, so the Node stopped syncing with it; the account reads `authentication_required` until someone signs it in again (an import with the same `logicalMailboxID` replaces the credential and clears it). |
| `refreshToken`, `password` | 1...16384 UTF-8 bytes without CR, LF or NUL. |
| `conversationKey` (message) | Required on every message the Node serves (snapshot pages, message results, search pages; delta changes stay coordinates): the message's conversation key ([conversation-key-v1](../conversation-key-v1/README.md)), `cv1_`, `cv1s_` or `cvl_` and 40 lowercase hex digits, never a `gmt1_` alias. The Node computes it at ingest from every header it stored (`node_messages.conversation_key`; a row the backfill hasn't reached is keyed from the same stored headers on read), before the wire narrows References to its 200 entries, so a device can't always recompute it: the mirror stores the Node's value (conversation-state design, D7). No capability gates it. Pinned by `protocol-v1.json` `messageResult.conversationKey*`. |
| `listUnsubscribe`, `listUnsubscribePost` (message) | The message's `List-Unsubscribe` (RFC 2369) and `List-Unsubscribe-Post` (RFC 8058) header values, unfolded, as the Node stored them at ingest (sealed at rest under the tenant data key like the bodies, opened on read): 1...4096 UTF-8 bytes without NUL, or `null` when the message has none (or a value was past 4096 bytes, which the Node drops rather than cuts). Always present in every message (`message-result.v1`, `snapshot-page.v1`, `search-page.v2`). The Node never follows a link; the app parses them. A message stored before the Node had them reads `null` until its provider sync writes it again; a later copy without the headers keeps the stored ones. |
| `username` | 1...512 UTF-8 bytes without CR, LF or NUL. |
| `host` | Lower-case DNS name or IPv4 address of 1...253 bytes. It starts and ends alphanumeric, and inner characters come from `a-z 0-9 . -`. |
| `port` | Canonical decimal string `1`...`65535`. |
| `security` | `implicit_tls` or `starttls`. |
| `roles` | `drafts`, `inbox`, `sent` and `trash` are required. `archive` is optional: it is omitted when absent, never null. Each path is 1...512 UTF-8 bytes, and the paths are pairwise distinct by exact bytes. |
| `limit` (account snapshot, mailbox page, view page) | JSON integer `1`...`200`, the same as the legacy snapshot and delta requests. |
| `after` (mailbox page, view page) | Optional, omitted for a first page, never empty or null: the opaque `nextCursor` of an earlier page, at most 4096 bytes. Never together with `before`. |
| `filter` (view page) | `kind` `flagged`, `unseen` or `thread`; `mailboxPath` (1...512 UTF-8 bytes without NUL) present exactly for `unseen`, `roots` exactly for `thread`. |
| `roots` (view page) | 1...256 message references (1...998 UTF-8 bytes without NUL), strictly sorted by UTF-8 bytes, each already normalized: no ASCII space or tab at either end, not both starting with `<` and ending with `>`, no ASCII capital letter. |
| `before` (mailbox page, view page) | Optional, omitted when absent, never null: `{messageID, receivedAt}`, a message ID (1...512 bytes) and an RFC 3339 UTC second (`YYYY-MM-DDTHH:MM:SSZ`, a date the calendar has, not year 0000), as a message's `receivedAt`. |
| `waitMilliseconds` (delta request) | Optional JSON integer `1`...`25000`, accepted only by `/v1/mail/deltas` on a Node whose `/v1/capabilities` lists `mail_deltas_wait.v1`. Omitted means `0` (answer at once); an explicit `0` is not canonical. When `after` is non-empty and the page is empty, the Node holds the request until a mail projection change of the Plainpost account commits (then answers the re-read page), the wait elapses, the client disconnects or the Node shuts down (then answers the empty page). A device holds at most 2 such requests; a third answers its empty page at once. A client sends it only once a capability read listed the feature, and never retries a refused read without it. The legacy `/v1/deltas` rejects the field as `invalid_request`. |
| `calendarFlags` (delta request) | Optional, present only as `true`, accepted only by `/v1/mail/deltas` on a Node whose `/v1/capabilities` lists `mail_deltas_calendar.v1`: the Node marks each upsert of the page whose message has a calendar part (`hasCalendarPart`). A client sends it only once a capability read listed the feature. The legacy `/v1/deltas` rejects it as `invalid_request`. It is a request member, not a page member, because the mail delta page is read strictly: an app that never asks is never sent `hasCalendarPart`. |
| `after` | Opaque cursor of at most 4096 bytes. |
| `messageIDs` | 1...200 identifiers (1...512 bytes), strictly sorted by UTF-8 bytes. |
| `records` | At most 200, strictly sorted by `messageID` bytes. `rfcMessageID` is always present, and it is null or 1...998 bytes. |
| `memberships` | At most 200 per record. They are strictly sorted by raw logical mailbox bytes, then `mailboxPath` bytes, so one logical mailbox and path appears at most once. |
| `mailboxPath` | 1...512 UTF-8 bytes. |
| `uid`, `uidValidity` | Canonical decimal strings `1`...`4294967295`. |
| `flags` | Strictly sorted, unique subset of `answered`, `deleted`, `draft`, `flagged` and `seen`. |
| `accounts` | At most 200. Logical mailboxes and provider identities are unique, and at most one account is `primary`. The Node chooses the order. The Node omits an account this family cannot represent (for example a stored non-ASCII identity or a generic profile without a composing identity). |
| `primaryState` (accounts) | `available`: exactly one listed account is `primary`. `unavailable`: the primary account exists but is omitted, so no listed account is `primary`; the secondaries are still listed. `none`: the Plainpost account has no provider accounts and `accounts` is empty. |
| `removed`, `unavailable` (accounts) | Optional; each is omitted when it names nothing, never null or empty. At most 200 logical mailbox IDs each, strictly sorted by raw bytes, and no logical mailbox is named twice in the answer (described in `accounts`, `removed` or `unavailable`). `removed`: provider accounts that were removed from the Node; the Node names one for 180 days, or until it is added again under the same logical mailbox. `unavailable`: accounts the Node holds but does not describe (an identity or mailbox the family cannot carry, a configuration that is switched off). A device removes its copy of an account that is not signed in on it only when the account is in `removed`. One in `unavailable` stays as it is. One in none of the three is unknown to the answer, which removes nothing: a Node before these members left out every account it could not describe. |
| `waitingAccounts` (mail delta page) | At most 200 logical mailbox IDs, strictly sorted by raw bytes. Each account's first import (baseline) is incomplete: it is outside the page scope and no change names it. A logical mailbox without an enabled provider configuration is never listed. When a waiting account completes, the scope changes and, for a client that doesn't read `resetAccounts`, the cursor becomes `stale_cursor` for every account, so changes of ready accounts made since the cursor are no longer delivered through it. Recovery is lossless only in this order: (1) bootstrap a fresh delta cursor with an empty `after`; (2) snapshot, through `/v1/mail/snapshot`, every account that `/v1/mail/accounts` lists and that the fresh page does not report as waiting (every ready account, not only the one that completed); (3) continue deltas from the fresh cursor. Changes committed between steps 1 and 2 are delivered again as idempotent upserts. |
| `resetAccounts` (mail delta page) | Only for a client whose `Plainpost-Features` names `delta_account_reset.v1`, and omitted when it names nothing, never null or empty. At most 200 logical mailbox IDs, strictly sorted by raw bytes, none waiting, and no change names one. Such a client's cursor is bound per account (issue #84, NA-1): one short digest per account, of its incarnation (the logical mailbox's creation) and its active provider mailboxes, plus the restore generation. An account new to the cursor (its first import completed, or it was added) or whose digest changed (a folder joined it after its first import, a UIDVALIDITY change, removed and added again) is named here and its changes up to the page are left out: the client snapshots that account again on its own (`/v1/mail/snapshot`) and goes on with the cursor, which binds it from now on. An account the cursor binds and the scope no longer has is dropped without a word (`/v1/mail/accounts` lists it as `removed`). Every other account keeps its place: nothing is downloaded again. A held read (`waitMilliseconds`) answers as soon as a page names one. A restore still makes the whole cursor `stale_cursor`. Over 128 accounts, or for a client that doesn't name the feature, the cursor stays bound to the whole scope and a scope change is `stale_cursor` for every account, as `waitingAccounts` describes. |
| `trustHeadChanged` (mail delta page) | Present only as `true`, only from a Node that orders its account's trust: a held request (`waitMilliseconds`) answered early because the Node's trust head moved. The client syncs its trust chain (`GET /v1/trust/chain`) and continues from `nextCursor`. A Node that follows Plainpost Central never sends it. The status result of such a Node also carries `trustHead` `{commitDigest, epoch, revision}`. |
| `changes` (mail delta page) | The legacy `change` shapes, at most 200, with three additions the legacy page never carries: an `upsert` may carry `hasCalendarPart` and `flagsOnly`, and a `membership_removed` may name its message (all below). |
| `flagsOnly` (mail delta page upsert) | Present only as `true`: the change is one of the message's flags or labels and nothing else. A device reads the message's coordinates (`/v1/mail/mirror/coordinates`) and sets the memberships and flags of the copy it holds; it reads the whole message only when it holds none. A message with another change in the same page is read whole. |
| `messageID` (mail delta page `membership_removed`) | The message whose membership left the mailbox, or `null` for a removal the Node could not name (a change published before the Node named them). A device re-coordinates the named message alone: it keeps the mailboxes the message is still in and removes its copy when none is left. For `null` it audits every message it has linked for the account, as it did for every removal. `threadID` stays `null`. |
| `hasCalendarPart` (mail delta page upsert) | Present only as `true`, only for a request with `calendarFlags`: the message has a calendar part, a `text/calendar` leaf inline or attached outside an inline forward (the provider MIME classifier the device's own sync and the Node's invitation reads use), as the Node recorded it at ingest or by discovery for older mail. It is how a client learns that an invitation carried only by an inline leaf (no attachment, no `.ics` name: Outlook's shape) is calendar mail, which the message's `attachments` never show. A page from an older Node, or for a request without `calendarFlags`, has no such member, and a client falls back to the message's calendar attachments. The legacy delta page never carries it. |
| `assignments` | At most 200 discovered mailboxes with the legacy shape. A non-null `logicalMailboxID` names the owning account or import result. |
| `state` (import) | `created`, `unchanged` or `replaced`. |
| `state` (removal) | `removed` or `absent`. |

## Extension point

A `node-sync.mail-delta-page.v1` change whose `kind` the reader doesn't know is
left out and the cursor still moves; everything else on the page stays strict.
`errors.md`, "Unknown change kinds", states the rule for readers and writers,
and `fixtures/mail-mode-v1.json` (`mailDeltaPage.reader.*`,
`mailDeltaPage.readerRejects.*`) pins it.

## Problems

Mail mode reuses `node-sync.problem.v1`. Problems never carry provider bodies.

- An identity mismatch is `unauthorized`.
- A logical mailbox bound to a different identity is `conflict`. So is an
  identity bound to a different logical mailbox.
- A missing Desktop client configuration is `unavailable`.
- A `/v1/mail/snapshot`, `/v1/mail/mailbox-page` or `/v1/mail/view-page` for a
  logical mailbox that the principal's account does not have is `unauthorized`.

## Security

Credential requests carry a refresh token or password only from a trusted
device to its own Node. Both codecs redact these request values from every
description, formatter, reflection and structured log.

### Mirror coordinates

`POST /v1/mail/mirror/coordinates` is the only mail-mode route that returns
provider identifiers (spec Amendment 3). The snapshot, delta and search
families, legacy or mail mode, still never carry them.

- **Who may call it.** Only a session principal with current trust: a device
  of the same Plainpost account whose request passed session authentication
  under the account's current trust epoch. The account comes from that
  principal, never from JSON. An unknown message ID and a message ID of
  another account are omitted in the same way, so the response never reveals
  whether a foreign ID exists. A message with no addressable membership is
  also omitted.
- **What it exposes.** For each known message: `messageID`, the RFC
  Message-ID (or null) and, for each membership, `logicalMailboxID`,
  `mailboxPath` (the provider mailbox name from IMAP LIST), `uidValidity`,
  `uid` and `flags`. A membership is listed only for an active provider
  mailbox epoch with an observed UIDVALIDITY and a raw ID that is a canonical
  decimal UID. After a UIDVALIDITY change, the retired epoch is omitted until
  the new epoch's baseline records its UIDs. A provider-confirmed tombstone
  has no coordinates. Omission therefore means "no addressable coordinates
  right now", not "deleted": a client removes a mirrored row only on a
  `membership_removed` delta that leaves no memberships or on `tombstoned`. The route never returns credentials, session material,
  bodies, attachments, labels or provider endpoints.
- **Why.** The Mac already holds the credential for these provider accounts,
  and direct IMAP sync already knows these coordinates. A native local store
  can then key mirrored rows by account, mailbox, UIDVALIDITY and UID, the
  same way it keys direct sync rows. The route gives a trusted device of the
  same account nothing that the device's own credential owner cannot read
  from the provider.
- **Bounds.** A request names 1...200 unique message IDs sorted by UTF-8
  bytes. Each result has at most 200 records and at most 200 memberships per
  record. The canonical family is at most 1,048,576 bytes. A result over that
  cap is `conflict`, and the client retries with half the batch. So is a
  message with two memberships at the same logical mailbox and path, which
  the closed family cannot represent. One database read covers at most 40,000
  membership rows.
- **Logging.** The Node logs only failed reads, and only in fixed vocabulary
  (`route=mirror_coordinates`, `outcome=failed` and the problem category).
  Message IDs, RFC Message-IDs, mailbox paths, UIDs and flags never reach a
  log.
