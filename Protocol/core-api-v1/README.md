# core-api-v1

The messages of the Go mail core's C ABI (Spec A, A2: `docs/plans/2026-11-07-shared-mail-core-spec.md`):
`Config`, the request and response envelopes, events, host requests and their replies. `core-api.schema.json` is the
IDL; `Scripts/protocol-codegen/codegen.py` generates `Services/PlainpostGo/core/api` and
`Sources/PlainpostProtocolTypes/Generated/CoreAPIV1.swift` from it.

## Fixtures

- `fixtures/messages.json`: each message type decodes and re-encodes to the same JSON, or is rejected. Readers:
  `core/api` (`TestVectorCoreAPIMessages`) and `CoreAPIV1VectorTests` (PlainpostProtocolTypesTests).
- `fixtures/calls.json`: requests through `pp_core_call` / `pp_core_submit` and their responses. Readers: `core/ffi`
  (`TestVectorCoreAPICalls`) and `CoreAPICallVectorTests` (PlainpostCoreBridgeTests, through the C archive).
  - From phase 5 each batch that adds requests puts their cases in its own `fixtures/calls-<domain>.json` (same shape,
    `calls.input`/`calls.expect`; case ids stay unique across the files). Both readers run every `calls*.json`,
    `calls.json` first (the Swift one since P5-r0b); a `calls…` file that isn't `calls.json` or
    `calls-<domain>.json` fails them.
  - A case's optional `input.before` lists requests sent through call first, each of which must answer ok: the
    seeding a case needs (client-runtime B1's `DebugSeedChanges`). Their events count toward `expect.events`.
- `fixtures/open.json`: `pp_core_open` outcomes, including out-of-range `Config` values. Same readers.

`vectors.schema.json` types each file's `input` and `expect`; `Protocol/validate-vectors.mjs` checks them.

## Versioning

Every object in this schema is **closed**: a decoder rejects a member it doesn't know, on the Go and the Swift side.
That contradicts "add an optional member" across separately shipped builds, and it's deliberate: the core and the app
ship together, built from one commit into one app (the Mac's app and service ship in one release), so both sides
always know the same members, and an unknown member is a bug, not a newer peer.

- Within one build, a change is additive: add the member to the schema, regenerate, and both sides know it.
- A change that must work across separately shipped builds (an app with an older or newer core, or a second consumer
  of the ABI) needs an `apiVersion` bump. The core accepts only its own version: another fails open with -2.

## Bounds

The schema's `minimum`, `maximum` and `maxLength` are enforced on both sides, from the generated constants: the Go core
fails an out-of-range `Config` at open (-1) and answers an out-of-range request with `invalid_request`; the Swift bridge
clamps what it sends (`hostTimeoutMs` to 1…600000, `memoryLimitBytes` to ≥ 0, `maxReplyBytes` to 1…268435456).

## Reply bound

Every response `pp_core_call` answers, and every response a submit's `CallResult` carries, is at most
`Config.maxReplyBytes` encoded (absent: 256 MiB, also its most). A larger one is answered as
`{"ok":false,"error":{"code":"reply_too_large","message":"<Kind>'s reply is over the <bound>-byte reply bound: …"}}`
instead, with an error `LogEvent` naming it. The bound holds before the reply is built, so refusing one costs about
the bound, not the reply: a read's message rows stop once their bytes pass it, a list of message summaries
(`MessagesResult`, `ThreadDetailResult`, `ConversationOpenResult`) is encoded a message at a time and stops at the first past it, and the C
archive copies a submit's `CallResult` event with a `malloc` that can fail (answering the call `reply_too_large`); the host fails that call as it fails any other (the Swift readers throw
`failed(code: "reply_too_large")`), so the caller asks for less: a `limit`, `bodies: false`, a page. The C archive also
answers `reply_too_large` when the host's `malloc` refuses a reply's copy (cgo's `C.CBytes` would abort the process
there). Why: an iPhone's core built a 501 MB `MessagesQuery` reply (every body of one account, for an AI job) and
aborted copying it to the app (2026-11-17). Cases: `call-reply-too-large`, `submit-reply-too-large`,
`call-messages-reply-too-large`, `call-reply-under-the-bound` (calls.json), `open-max-reply-bytes-*` (open.json), `response-reply-too-large`
(messages.json).

## Budgeted body reads (issue 91, AR-13 P3)

The readers whose replies carry whole bodies stop at a byte budget, so a phone's core can run under a 32 MiB reply
bound; the iPhone app sets it (`PlainpostCoreRuntime.iPhoneMaxReplyBytes`), the Mac keeps the default. Design
and measurements: `docs/plans/2026-11-21-core-api-cursors-design.md`, P3.

- **What counts.** A message counts at its encoded size in the reply (every string as encoding/json writes it, with
  HTML escaping: `<`, `>` and `&` are six bytes each, so marketing HTML weighs about half again its stored size),
  never less, at most 512 bytes more. A page stops *before* the message that would take it past the budget; its first
  message always comes; no body is ever cut.
- **`MessagesQuery.maxBytes`** (1 KiB … 256 MiB): a page also stops at it and answers `next` for the rest (it isn't
  part of the cursor, so a caller may change it between pages). Without it, a page **with bodies** stops at three
  quarters of the core's reply bound (the default budget), so a caller that follows `next`, as the Swift
  `messagesQueryPages` does, is never refused for its page; one without bodies stops only at `limit`. A single
  message over the reply bound is still `reply_too_large` without `maxBytes`.
- **`Messages.maxBytes` and `after`**: with `maxBytes`, a page in `Messages`' order (oldest first) and `next`; the
  same ids (a set: any order) and `bodies` with `after: next` read the rest; other ids or bodies are `stale_cursor`.
  Without `maxBytes`, one reply as before (the Swift reader halves a refused batch).
- **By reference, not truncated.** With `maxBytes`, a body part over half of it is never loaded, and a message that
  alone would pass it leaves its HTML body, then its plain body, out: the summary carries `body` empty or `bodyHTML`
  absent and `MessagesResult.bodyRefs` (`[{messageID, parts}]`, in the messages' order) names the part, which
  `MessageBody` reads (inline up to 64 KiB, a tmp file, or the host's `destination`). Why not a truncated body with a
  flag: these readers feed reply and forward quoting, export and the AI's whole-message reads, where a silently cut
  body changes what the user sends; the reference reuses the hand-off `ConversationOpen` already has, and a caller
  that wants only text skips the HTML part.
- **`KnowledgeSearch.ranked.bodyExcerptBytes`** (1 … 65536): each candidate's message carries at most that many bytes
  of its plain body (the preview when the stored text is empty), cut at a character boundary, and no `bodyHTML`;
  `bodyTruncated` says the stored body had more. Ask Mail sends the model 1,400 characters of a body, so the excerpt
  is the part it uses. **`ranked.maxBytes`**: the candidates stop, in rank order, before the one past it, and the
  rest are `moreMessageIDs` (rank order) for a follow-up `Messages` read. The ranked scan no longer loads bodies at
  all (it read 4 × limit of them before keeping limit).
- **`ConversationOpen.maxBytes` and `inlineNewest`**: bodies (each still at most `inlineBodyBytes`) come inline for
  the opened message first, then from the newest to the oldest, while the reply stays within `maxBytes` and at most
  `inlineNewest` messages carry theirs; the walk stops at the first that doesn't fit and the rest are `bodyRefs`.
  Every message's headers, preview and attachments come regardless (a 150-message conversation's headers are
  ~0.2 MiB), and drafts as before. The reader reads a collapsed message's body when it expands (P4), or several with
  `Messages{ids, maxBytes}`.
- **Calls.** `fixtures/calls-pages.json` (`pages-messages-*`, `pages-open-max-bytes-*`, `pages-open-inline-newest-*`,
  `pages-open-budget-*`, `pages-max-bytes-*`; `pageThrough` and `cursorFrom` follow a `MessagesResult`'s `next`, and
  a `MessagesResult` is projected as its description says), `knowledge-ranked-excerpt*` (calls-search.json); Swift's
  reader is `CoreAPICallVectorTests`. Go: `TestBudgetedPagesAreTheWholeRead`
  (pages plus their refs are the unbudgeted read), `TestBudgetedReadersAnswerUnderASmallBound`,
  `TestReplyBoundReadersMeasure` (the phone store), `TestSummaryWireBytesIsAnUpperBound`,
  `TestKnowledgeSearchExcerptsAndBudget`.

## Provider requests (Spec A phase 3)

`SendSMTP`, `SendGraph`, `OAuthExchange`, `OAuthRefresh`, `GoogleProfile`, `MicrosoftVerify` and `DetectProvider` do
network I/O, so they're submit only (`pp_core_call` answers `unsupported_request`). Each request carries its own
credential and ends by its `timeoutSeconds` (or the kind's default), by `CancelSubmit{callID}` (a call) or by close.

- **Role allow-list.** A reader core submits only `DetectProvider`, `OAuthExchange` and `GoogleProfile`; the others
  answer `forbidden` there (`core/ffi`, `readerNetworkAllowList`, pinned by a test and by `calls.json`).
- **Failures.** A provider's refusal is `{"ok":false,"error":{"code":"provider_failure","providerFailure":{…}}}`:
  the facts and a coarse kind, which `Protocol/provider-failure-v1` maps to each app's errors.
- **Message bytes.** At most 64 KiB inline (`inlineBase64`); above that the host writes
  `<dataDir>/tmp/<role>-<uuid>.eml`, passes its `path`, and deletes it when the call returns. The core reads only a
  regular file directly inside `<dataDir>/tmp/` named for its role (no symlink), and at open deletes its role's
  files there older than an hour.
- **Test anchors.** `SendSMTP.trustAnchorsDER` needs `Config.allowTestAnchors`, which only DEBUG builds of the
  Swift bridge set; otherwise the request is `forbidden`.
- **Trusting a host's fixture.** `DebugTrustCertificate{certificateDER}` (debugHooks and allowTestAnchors; call or
  submit) adds a test certificate to the roots the core's provider connections trust for the rest of the process
  (sync IMAP, account SMTP, account setup's IMAP check) and to this core's provider HTTP (OAuth, Graph), so a TLS
  fixture the Swift side runs (the iPhone app's DEBUG fixture launch, the bridge tests) needs no anchors per request.
  Without allowTestAnchors it is `forbidden`; a certificate that isn't base64 DER is `invalid_request`.
- **Fixture.** `DebugStartSMTPFixture` / `DebugSMTPFixtureReport` (debugHooks only) run a scripted SMTP server inside
  the core, so the bridge tests reach a TLS server on the iOS simulator too.
- **Scripted detection.** `DebugDetectProviderScripted` (debugHooks, submit only) runs `DetectProvider` against a
  `Protocol/autoconfig-v1` detection.json case's scripted DNS and HTTP world, so the Swift reader of that family runs
  through the ABI without the network.

## Accounts and the SecretStore port (phase 4, P4-b)

- **Registry.** The core keeps the device's accounts: a writer in its store's `core_accounts` (CR-3), which it loads
  at open, a reader reading the same file for `Accounts`. The registry calls (CR-5, below) add, sign in and delete
  them. The apps use only those since CR-6; `RegisterAccount` stays for test and fixture seeding, and `RemoveAccount`
  refuses (`store_refused`) an account whose source is Node-backed and whose deletion isn't recorded: a release
  would read its missing row as "not signed in here" and delete it with its mail. An OAuth
  account's servers must be its provider's unless `Config.allowTestAnchors` (test builds), and it refreshes with the
  build's client (`Config.oauthClients`) unless its registration named one.
- **Secrets.** A registered account's credentials are read and written through host requests: `SecretGet`,
  `SecretPut` (with `revision`, a compare-and-swap) and `SecretDelete`, each naming a `secretRef` (account ID and
  one of the four mail credential kinds). The apps answer them from the credential vault (`CoreSecretHost`; on the
  Mac in the service). Each waits at most `Config.hostTimeoutMs`.
- **Account forms.** `SendSMTP`, `SendGraph` and `OAuthRefresh` take an `accountID` instead of inline credentials.
  The core then does what the apps' Swift did: drop a refused token, refresh and retry once; persist a rotated
  refresh token (`SecretPut`) before the new access token is used; send a Microsoft OAuth account's mail through
  Graph first (Mail.Send gate, one retry on 401, SMTP fallback, 5.7.139 as `authFailed`, or `tooLarge` when Graph
  couldn't take it for its size). The inline forms stay until the apps switch (P4-f) and go in P4-g.
- **Events.** `AccountState` reports `needsSignIn` (a refused grant or refreshed token; nothing more goes out for
  the account until it is registered again), `unavailable` (its secret couldn't be read) and `ok` again.
- **Errors.** `unknown_account` (no such registration), `credential_unavailable` (the secret is missing).
- **Fixture.** `DebugStartHTTPFixture` / `DebugHTTPFixtureReport` (debugHooks only) point the core's provider HTTP
  at a scripted server on 127.0.0.1, so the bridge tests script token refreshes and Graph answers.

## The account registry calls (core-account-registry design §2.4, CR-5)

- **`Accounts`** (call or submit, either role): the registry with each account's mail source, without an account
  whose deletion is under way. `loaded` is false, with no accounts, while the store can't be read (a reader before
  its writer made the file, a reset, another schema): never "no accounts".
- **`AddAccount{profile, credentials}`** (submit, writer; the Mac app reaches it through the service, `app`
  admission): checks the servers (VerifyIMAP's IMAP check, then an SMTP login), works out the `acc2_` ID from email
  and scope, puts the credentials into the vault (`SecretPut`, once) and writes the registry row, its Direct source
  and the setup's INBOX in one transaction, then emits `AccountsChanged`. An ID already there answers
  `alreadyOnDevice` and checks nothing. Each server's protection comes from host and port (`core/policy/transport`);
  a request's own `security` is a test build's (`Config.allowTestAnchors`: the DEBUG mail fixture's TLS on loopback),
  otherwise `forbidden`. Credentials are `password` (Gmail mail too, with an app password: #50) or `microsoftOAuth`
  (with the access token for the check, or refreshed once with `Config.oauthClients.microsoft`); there is no Google
  mail sign-in.
- **`UpdateAccount`** (submit, writer): display name, Sent folder, servers, or new credentials, which clear
  `needsSignIn` and may change the sign-in kind (the old kind's secrets go after the row is written). New servers or
  credentials are checked first.
- **`DeleteAccount`** (submit, writer): records the deletion (`core_account_deletions`), purges the mail, erases the
  calendar, deletes the secrets, removes the registry row and source, then emits `AccountsChanged` and answers the
  purge (`AccountDeleted`). A failed step leaves the deletion recorded; the next `DeleteAccount` or the writer's next
  open finishes it.
- **Credentials** cross core-api only in `AddAccount` and `UpdateAccount`; the core never stores, logs, echoes or
  reports them (`core/ffi` `accounts_calls_test.go` checks events, responses and the store's files for a canary).
- **`SecretProbe{ref}`** (host request): `present`, `absent` (only from a read that succeeded) or `unreadable`.
- **Events.** `AccountsChanged{accountIDs}` replaces `NodeAccountsChanged`.
- **Calls.** `fixtures/calls-accounts.json`.

## Node mail mode's store writes (phase 4, P4-e2)

- **Requests.** `ApplyMirrorBatch` (the Node mirror, its unread counts, bulk hiding), `JournalIntent` (the mail intent
  journal, Node send intents, mail sources) and `QueuedChange` (queued and confirmed mail changes) each carry 1…256
  typed ops (`mirrorOp`, `journalOp`, `queuedOp`) and answer one result per op, in order (`<Op>Result`). Each op is
  the port of one `SQLiteMailStore` write method of Node mail mode (plan decision 16), in `core/store/sqlite/node_*.go`.
- **Transactions.** The ops of one request run in one write transaction of `core-mail.sqlite`, all or nothing, and
  append their `core_changes` entries (kinds `mailbox`, `accounts`, `operations`: `MailStoreChangeSignal`'s scopes).
  The Swift store (`CoreNodeMirrorStore`) sends one op per request, so each method keeps its own transaction.
- **Role.** Local writes without network: `call` or submit; a reader core answers `forbidden`.
- **Refusals.** A refused write answers `store_refused` with `error.storeRefusal`: Swift's `NodeMailModeStoreError`
  cases, `invalidMailSource` (`AccountMailSourceError.invalidSource`) and `nodeSend*` (`NodeSendIntentError`).
- **App-DB halves.** A write that also touches the app DB runs the core part first and the Swift part after it: the
  op takes the app-DB facts it needs as members (`accountExists`, the unresolved-job facts of `ReplaceMailSource`)
  and returns what the Swift side writes (`CommitMirroredMessage.newMailCandidate`, `ReplaceMailSource.endDirectWork`).
  A Direct sync of an account that joins its Node meanwhile isn't a fact the app passes any more: every sync write
  checks the account's source in its own transaction and the pass stops (R4).
- **The device's account writes (P4-f1b).** The same families carry the device's moved-table writes that aren't
  mail actions (`core/store/sqlite/device_accounts.go`; `CoreMailStoreWriting`'s Accounts block on the Swift side):
  `CacheAccountSetup` (account setup's inbox and Direct source; a stored direct generation-1 source is kept, so a
  retry after a crash before the `accounts` row succeeds), `SaveSyncPreferences` and `SaveMailboxSyncPreference`
  (the rows the device engine reads when it syncs), `PurgeAccountMail` (account deletion's core part, run before the
  Swift part: the account's messages, memberships, threads, mailboxes, drafts, send requests, labels, preferences,
  sync state, rule-run items and what `store_split_account_deleted` cascaded; fenced by the expected source
  generation (a missing source passes), idempotent, logging `removed`, `rethreaded`, `draftDeleted` and `accounts`.
  ST-10: one short transaction hides the account's mail from every read, records the purge (`core_account_purges`)
  and, unless one is, the account's deletion (`core_account_deletions`), then its messages and threads go about 500
  a transaction. The deletion is what resumes it: a purge a crash or a quit left part done is finished by the next
  `DeleteAccount` or the writer's next open, whose first step is `PurgeAccountMail` again (its fence is skipped while
  the purge is pending); a write that gives the account a source again drains it first. An account whose own purge
  is pending keeps nothing of another's. A batch that fails is retried at half its size down to one message, which
  is then dropped (removed though another account held it; its sync fetches it again). `removedMessageIDs` and
  `preservedMessageIDs` name every message the account's purge removed and moved, in this call or an earlier,
  interrupted one (`core_account_purge_messages`, emptied when a call reports it). The hide commits before the
  batches run: when a batch then fails, the call answers the error though the hide committed, and the purge stays
  pending and hidden under its deletion), and the
  mirror op `RecordDesiredSeen` (a Sync Node account's read/unread shown before its Node answers). Until CR-6
  account removal stays two requests: `RemoveAccount` is the account registry's (the core's `core_accounts`, with the
  secrets through the host, submit only when it deletes them); `PurgeAccountMail` is the store's, a synchronous
  `call` with refusals and the IDs the Swift half clears. `DeleteAccount` (CR-5) does both, and the calendar, in one
  request.
- **DEBUG-only parents, release kinds (P6-f, phase 6 plan decision 6).** `ApplyMirrorBatch`, `JournalIntent` and
  `QueuedChange` are DEBUG-only: without `Config.debugHooks` they answer `debug_disabled` (as `DebugSeed` does); they
  stay for DEBUG seeding and tests. The ops a release host still writes go through three release kinds, each a subset
  of its parent's union with the parent's transaction, role and refusal rules, answering the parent's result:
  `AccountStoreWrite` (`accountStoreOp`: `CacheAccountSetup`, `SaveSyncPreferences`, `SaveMailboxSyncPreference`,
  `PurgeAccountMail`, `AdoptImplicitDirectSources`; answers `JournalIntentResult`, with `JournalIntent`'s side effects: the IDLE watches follow
  `SaveSyncPreferences`, a Direct source write wakes the hosts' replay; `AdoptImplicitDirectSources` gives each listed account without a
  source row the Direct source at generation 1, leaving any stored row alone, and the writer hosts send it once at start), `HostMirrorWrite` (`hostMirrorOp`:
  `RecordDesiredSeen`, `WithdrawSeenIntent`, `HideForNodeBulkJob`, `MarkNodeBulkJobScheduled`, `ReleaseNodeBulkJob`;
  answers `MirrorBatchResult`) and `HostQueuedWrite` (`hostQueuedOp`: `ShowNodeMailRuleRun`; answers
  `QueuedChangeResult`). An op outside the kind's union is `invalid_request`. Calls: `fixtures/calls-host-store.json`.

## Device sync (phase 4, P4-c)

- **Store.** A writer opens `<dataDir>/core-mail.sqlite` at open (core/store/sqlite); a file at another schema
  version is wiped and the open is followed by `StoreReset` (seq 1). A reader opens it read-only once it exists.
  (R4) One writer per `dataDir`: an `flock` on `core-mail.sqlite.writer-lock` refuses a second, whose open fails with
  -4 (store unusable; so does a busy file or one that can't be moved aside). A file the writer can't read is moved
  aside (`core-mail.sqlite.reset-<ns>`), never deleted, and a file missing after a writer made one is a reset too.
  Every file a writer creates has a new **epoch**, returned in `ChangesSinceResult.epoch`: a host keeps it with its
  acknowledged seq and replays from 0 when it changes, even if it missed `StoreReset`. After a reset that wiped the
  caches, mail that arrived before it runs no rules and raises no `NewMail`.
- **Reset Mail Storage.** `ResetStore` (writer; submit only: `unsupported_request` through `pp_core_call`) stops the sync, moves the file aside, starts a new one
  with the user content carried over (`ResetStoreResult{epoch, carryOverPending}`) and sends `StoreReset`;
  `Config.resetStore` does the same at open, for a writer whose open failed with -4. `CarryOverHeld` (writer; submit
  only too) brings the held file's user content over once the host's storage is ready. Both cancel the running read
  submits first (`store_unavailable`), so a long search holds neither them nor the reads queued behind them, and
  `pp_core_lifecycle` never waits for either (it signals the live engine; one a reset starts takes on the last state).
- **Requests** (writer only): `SyncNow{accountID?, background?}`, `HistoricalSync{accountID, mailbox?}` and
  `RunFor{deadlineMs}` are submit only. An account's passes take turns, the user's first: a `SyncNow` without
  `background` (and an IDLE wake) goes before a background pass, a `HistoricalSync` and the engine's own retries, which
  yield to it at their next page (docs/plans/2026-11-20-sync-priority-and-health.md). They follow Swift's sync triggers: a `SyncNow` the user asked for (no
  `background`) re-reads every flag on a server without CONDSTORE and raises no `NewMail`; one with `background: true`
  (the foreground monitor's period), `RunFor` (a BGTask) and an IDLE wake raise `NewMail`, with the flag sweep paced.
  An account with `onThisMac` IMAP syncs in plaintext only to a loopback host and peer (Proton Mail Bridge). The sync
  reads its rules from the core's own definitions (`core_mail_rules`) at each page and routes them (CR-9, below); the
  host's `SetMailRules` push is gone.
- **Config.** `syncIdle` keeps an IDLE watch on each registered account's INBOX (the Mac service);
  `newMailWindowSeconds` is the NewMail window (default 900; the iPhone widens it).
- **Lifecycle.** `suspending` and `terminating` stop IDLE, the mail job runner and every pass (each page commits with
  its cursor); `foreground` restarts them. `pp_core_lifecycle` returns at once; a host that must know they stopped
  (the iPhone's background-task expiry) sends `Checkpoint{waitMs}` (≤ 10 s), answered `CheckpointResult{stopped}`.
  The user's commits (sends, mailbox actions, draft sync) are neither stopped nor waited for.
- **Events.** `SyncState` (progress), `MailboxChanged{accountID, mailbox?, seq}` (replay `ChangesSince` from the
  acknowledged seq), `NewMail{accountID, ids, suppressed}` (also in the change log as `newMail` and
  `newMailSuppressed`), `StoreReset`. The change log's sync kinds: `mailboxChanged`, `removed`, `softDeleted`,
  `rethreaded`, `threadsGainedMessage`, `newMail`, `newMailSuppressed`. A `rethreaded` entry of the header rule (phase 5,
  P5-h1a) names one message and carries its move as `detail` (`{message, from, to}`, from absent when it had no
  thread): Swift's replay rekeys the message's Auto Draft and drops a summary whose conversation is gone.
- **Fixture.** `DebugStartIMAPFixture` (debugHooks only) serves the phase 0 spike corpus from providertest inside the
  core, so the bridge tests sync on macOS and the iOS simulator.

## Mail actions, drafts and the outbox (phase 4, P4-d2)

- **Actions.** `MailboxAction{accountID, messageID, action}` (submit only) runs Swift's Direct actions in the core:
  read/unread write locally and a mail job stores `\Seen`; flag, move, archive, delete and delete permanently run on
  the server first, then the store records what it confirmed; Mark as Spam / Not Spam are moves. Every duplicate
  copy moves with the message; Gmail archives by dropping `\Inbox` (plan decision 14). `SetMessageLabel` is local.
- **Drafts.** `SaveDraft{draft}` stores Swift's `Draft` (as `draftRecord`) in Swift's encoding and answers its
  `contentHash`; `DeleteDraft`; `RenderDraft` is pure (`call`, any role). Change kinds `draftSaved`, `draftDeleted`.
- **Sending.** `SendDraft{draftID, expectedHash}` (submit only): the DirectSendIntent states reserved → submitting
  → sent | uncertain, the Sent copy (APPEND unless Gmail or Microsoft file it), the local Sent copy. A send lost
  after DATA is `send_uncertain`, never resent. `DeliverApprovedSend` / `DenySend` are the approved-delivery and
  deny-send jobs, and `CancelSendRequest` (P4-f2) is `cancelSendRequest` (pending → cancelled; the audit row stays
  the host's); change kind `sendRequestsChanged`. Undo Send stays in the UI.
- **AI writes** (plan decision 17): `SetClassification`, `SetAILabels`, `MarkAutoDone`.
- **Auto Done** (docs/plans/2026-11-29-auto-done-in-core-design.md): the writer's `autoDone` wake-group member marks
  Done (a store-first archive as the rule's) the Inbox mail a Smart Inbox label with Auto Done labelled, on every
  device, Direct and Node-backed alike; no host runs it. `SetAutoDoneHost{enabled, messageIDs?, conversationKeys?,
  holdSeconds?}` (call or submit, writer only) is the host's part: the device's AI switch (kept with the store) and
  the conversations open or named by a parked reply, held for `holdSeconds` (default 180) unless renewed.
  `AutoDoneStatus` (writer only) answers `failing` while an archive waits for its retry. `auto_done_log` rows carry a
  reason: `done`, `kept` (moved back to the Inbox on this device) or `leftInbox` (a sync saw a labelled message leave
  the Inbox); any keeps the message from Auto Done. A Node-backed account's `done` and `kept` go to every device as the
  core kind `auto_done.v1` (record ID `m_` + hex SHA-256 of the Node message ID; payload `{kind, messageID, labelID,
  reason, at}`); a pulled one adds a row unless one is there, and its tombstone removes nothing.
- **Send & Done** (docs/plans/2026-11-29-parity-core-design.md, section 1): `ArmSendAndDone{id, accountID,
  messageID, sends: [{jobID}], undoWindowMs?, reach?, leftOut?}` (call or submit, writer only) keeps "once these sends
  went out, mark this conversation Done" in `core_store_meta` (`client.carried.send-and-done.<id>`, carried over a
  bump). The first arm reads what the Done takes with `reach` (`message`, or `conversation` with `requireMember`) and
  `leftOut`, as the shell hid it; an arm again of a waiting ID adds the jobs it didn't name and drops none. The core
  tells each send's route (a job of its `core_jobs`: `device`; else a Node-backed account's: `node`). The writer's
  `sendAndDone` wake-group member reads each send (`device`: its `core_jobs` row, Done-ready once done or waiting to
  try again; `node`: the Node's `sendLater` listing, at most every 5 s per account, Done-ready once done or listed
  past its due time) and then archives the snapshot's messages still in the Inbox as one person's `PerformAction`
  (undo title "Done", the arm's window). `CancelJob` and `CancelScheduledMail` of a send end it `cancelled`; a failed
  send `notSent`; a day unsettled `expired`; a refused archive `failed`. Writes after the first are compare-and-set
  on the record's version; each end is one `SendAndDoneEnded{id, accountID, messageID, outcome, undoEntryID?,
  failure?}` event, kept ten minutes for `SendAndDoneStatus{id}` (a read, any role; `not_found` past that). No sends:
  the send went, so it is made now.
- **Reminders refresh** (same design, section 3): the writer's `reminders` wake-group member emits
  `RemindersChanged{accountIDs}` (empty: any account) when the Reminders lists may have changed: a reminder kind's
  job scheduled, cancelled, done or failed, a `JobDue`, a routed schedule write, a Node mirror commit, a finished
  Direct pass, and a Node-held reminder's due time from the Node's last listing; 2 s after the last cause, at most
  10 s into a burst, store-driven ones at least 30 s apart, a `JobDue` or a due time whatever the gap.
- **Labels and rules** (P4-f1b; call or submit, writer only). `MailLabelWrite{ops}` runs, in one transaction,
  `UpsertMailLabel` (Swift's `upsertMailLabel`), `DeleteMailLabel`, `MergeMailLabel{from, into}` (assignments and
  exclusions move, `from` goes), `DropRuleLabels{ruleID, labelIDs?}` and `ReplaceRuleLabels{ruleID, messageID,
  labelIDs}`, then rebuilds the touched messages' `labels_json`; change kinds `mailboxChanged` and `labelDeleted`
  (the host drops its own rows that named the label). `RecordRuleActions` is `enqueueMailRuleActions`: the held
  `mail_rule_message_actions` rows plus the core's seen and rule-move jobs (the keys a sync pass uses, so they are
  queued once; `availableAt` is the Undo window), and the journal runs at once. `MailRuleRunWrite{ops}` writes an
  existing-mail run's items: `InsertRuleRunItems`, `FinishRuleRunItem`, `CancelNodeRuleRunItems` and
  `CancelRuleRunItem` (cancels the item's jobs not yet due and gives the message back), answering each op's `changed`.
- **Mail jobs.** The core's `core_mutations` journal runs the seen pushes, rule moves (Skip Inbox, Move to Junk) and
  any action a crash interrupted, with Swift's backoff; it starts at open. Errors: `mail_refused` (the text to show),
  `not_found`, `draft_conflict`, `wrong_account`, `send_uncertain`, `already_submitted`, `sent_not_recorded`.

## The store's read calls (phase 4, P4-e1)

- **Requests** (call or submit; reader or writer; never network): `MailboxPage{query}` and `MailboxCount{query}`
  (`mailboxQuery.list`: mailbox, folder, flagged, sent, done), `UnreadCounts`, `FolderUnreadCounts`, `ThreadDetail`,
  `MessageAccount`, `ReadThread`, `MessageAttachments`, `Mailboxes`, `MailSources`, `ChangesSince{seq, limit}`; and
  `TrimChanges{belowSeq}` on the writer (a reader answers `forbidden`). Each is a `SQLiteMailStore` read ported in
  `core/store/sqlite` (P4-a2) and answers row for row what Swift answers (`TestReadsMatchSwiftStoreThroughTheABI`
  runs the Swift-captured query fixture through `Call`).
- **A conversation's drafts.** `ThreadDetailResult.messages` leaves out a draft (a message whose every copy in its
  account is in a `\Drafts` folder, a role-less folder named Drafts, or flagged `\Draft`) unless it is the message
  asked for: a reply saved to the server never reads as sent mail. `drafts` lists them (`threadDraft`, oldest
  first, none being erased), each with the copy a reply continuing it takes over and `draftID`, the device's draft
  that owns it. `SaveDraft` takes such a copy over when a draft names it (`serverDraftUID` in
  `serverDraftMailboxID`) and the core records none for the draft: only a live draft copy of a Direct account that
  no other draft owns, so the next server copy replaces it and a send or discard erases it.
- **Rows.** `mailboxListMessage`, `messageSummary`, `mailThread`, `attachmentMetadata`, `mailboxRow`,
  `mailSourceRow`, `coreChange`: an absent member is nil, times are seconds since 1970. The host adds what lives in
  the app DB: the reminder chip, the Inbox split tabs, each account's Sent folder (`sentMailboxes`).
- **Connections.** Both roles read through read-only connections, so a sync commit on the writer never holds a
  read up. A reader opens the file on its first read after the writer made it (`store_unavailable` until then), and
  reopens it when the writer started it over (`StoreReset`), checked at most every 500 ms.
- **Budget.** A 50-row page costs about 0.6 ms of ABI and JSON on top of its query on the Mac
  (`TestReadPageJSONCost`; Spec A2's budget is 2 ms).

## Send requests and server drafts (phase 4, P4-d3)

- **Send requests.** `RequestSend{draftID, actor, reason?}` (call or submit) is `SQLiteMailStore.requestSend`:
  `SendRequestPolicy` (Go `core/policy/sendrequest`, pinned with Swift by `Protocol/send-request-v1`) makes the
  pending `srq_<draftID>` in Swift's payload encoding; it replaces the draft's earlier request unless an approval can
  still send it or may have sent it (`mail_refused`, Swift's text). With `idempotencyKey`, `expectedHash` and
  `requiredDraftIDPrefix` it is the browser reply's authorization: the delivery under the key (or an uncertain,
  unfinished or, while the request says sent, completed one for the request and actor) answers as `receipt`, and
  otherwise the host sends with `DeliverApprovedSend{…, idempotencyKey}` under the same key. `forbidden` for an actor
  without `requestSend` or another client's draft. The audit row stays the host's.
- **Server drafts.** `SyncDraftToServer{draftID, mailbox?}` (submit only) is `syncDraftToServer`: APPEND with
  `\Draft` to the `\Drafts` folder, `serverDraftUID`/`serverDraftMailboxID` recorded in the draft. The core keeps the
  copy's UIDVALIDITY (`core_server_drafts`) and erases the copy a resave replaces, and the copy of a draft sent
  (`SendDraft`) or deleted (`DeleteDraft`), with a `serverDraftErase` mail job: exactly that UID under that
  UIDVALIDITY. Swift never erased earlier copies; this is a deliberate change, the Node's draft behaviour.
- **Attachments left for later.** A Direct account's sync does not download a part over 1 MiB (decoded, as the
  server declares it) with its message (issue #60): `attachmentMetadata.pending` is true for it, `byteCount` is the
  declared size, `sha256` is empty, and `AttachmentBytes` answers as for a part the message doesn't have.
  `DownloadAttachments{accountID, messageID, partPaths}` (submit only) downloads the named parts when one is opened
  or the message is forwarded, and `DownloadAttachments{…, inlineWithin}` the images its body can show inline when
  the message is opened (`inlineImagePart.pending` marks them). The answer says `downloaded`, `unavailable` (the
  server could not be read now; the next open asks again) or `gone` (the server has no copy of the message any
  more). Nothing downloads in the background.
- **Bounds.** Every phase 4 store and mail request (P4-c, P4-d2, P4-d3, P4-e2) is checked against the schema's
  `maxLength`/`minLength`/`maximum`/`minimum`/`maxItems`/`minItems` before dispatch (`core/ffi/bounds.go`; out of
  range is `invalid_request`). `core/ffi/bounds_test.go` walks the schema, so a new bounded member it misses fails.

## Search (phase 5, P5-S1)

- **Requests.** `Search` (one page of hits), `SearchSuggestions`, `SearchIndexState` and `KnowledgeSearch` (Ask Mail's
  lexical retrieval: `ranked` is `rankedMailSearch`, `phrase` is `searchMessages`) read the core's search index; call
  or submit, on a reader or a writer, never network. `ParseSearchQuery` (expression, tokens and canonical query, the
  query's error in the result, and with a `selection` the suggestion context; with a `scope` the request-level parse)
  and `ParseReminderDate` are pure: no store is read, so a reader answers them before its file exists. Each is the port
  of Swift's (`SQLiteMailSearchService` and `ReminderDateParser`, deleted in P5-S2b; `MailSearchQueryParser`, deleted in
  P5-f), pinned by
  `Protocol/search-results-v1`, `search-query-v1` and `reminder-date-v1`.
  `SearchRefinements{query, scope, hasResults, accounts?, senders?, now, timeZone}` is pure too: the Refine chips
  above a result list (Search all mail, From, Has attachment, Date, Account), each chip or option with the
  `{query, scope}` it leads to, from the query's field tokens (parity-core design, section 2; `calls-search.json`).
- **Explicit inputs.** `now` (seconds since 1970) and `timeZone` (an IANA name; not the process's `Local`) are the
  host's: the core never reads the wall clock or its own zone for grammar. The zone's rules come from the platform's
  zoneinfo, as Foundation's do; the tzdata the archive embeds is only a fallback (P5-S2b: Go reads no platform zone
  source on iOS, and its embedded copy is as old as the Go release). `ParseReminderDate` also takes the locale's
  `monthFirst` and `twentyFourHourClock`.
- **Refusals.** A search the core refuses as Swift's `MailSearchError` did answers `search_failed` with
  `error.searchError` (`INVALID_QUERY`, `UNSUPPORTED_FIELD`, `UNSUPPORTED_VALUE`, `REQUEST_TOO_LARGE`,
  `INVALID_CURSOR`, `STALE_CURSOR`, `SEARCH_REBUILDING`, `SEARCH_UNAVAILABLE`). The schema bounds the transport only, well
  above the engine's own limits (64 accounts, 256 mailboxes, 256-byte identifiers, 2048-character queries), so those
  answer as Swift's did.
- **Cursors.** Opaque, HMAC-authenticated with the file's `search_cursor_key` (made by the DDL, so readers and the CLI
  share it), carrying the keyset boundary, the first page's `now`, the query fingerprint, the revision digest of the
  accounts searched and the key's ID. A cursor from another query, mode, scope or page size, from before the index
  moved, or from before a store reset (another key) is `STALE_CURSOR`; one that doesn't authenticate or is more than a
  day old is `INVALID_CURSOR`.
- **Cancellation.** A submitted search stops when the host sends `CancelSubmit` (answering `closed`), and a writer's
  `ResetStore` cancels it first (`store_unavailable`). The engine keeps a guard statement running on the search's
  connection, so SQLite never clears the interrupt (a cancel that lands as a statement starts isn't lost).
- **Repair.** `RepairSearch` (writer only, submit only) runs the repair pass over an ImportPending copy (the
  `search_repair` marker absent): every message's document is recomputed with the core's projection writer, keeping the
  sync metadata it was stored with; only documents that differ are written and the index stays ready. A writer open
  with the marker absent runs it too. It answers `RepairSearchResult{done, checked, rewritten}` once the pass ended.
  A writer's open also clears the marker once per file (`search_backfill_node`, P5-f) when Sync Node mail is stored
  without a search document (mirrored by a build before the mirror wrote the index): a one-time catch-up.
- **Calls.** `fixtures/calls-search.json`.

## Triage (phase 5, P5-T1)

- **The context.** The split, sender-override, account-address and reminder-return definitions stay in the app DB
  until phase 6 (plan decision 8). The host reads them for every triage request (`SQLiteMailStore.triageContext()`, no
  cache) and passes them inline as `triageContext`, with its clock and IANA zone for a split's `query:` criterion.
  Since P6-u2 `splits`, `overrides` and `returns` are each optional: one left out is read from the core's stored
  definitions (below); the account addresses, Smart Inbox switch, clock and zone always come from the host.
- **Reads** (call or submit, reader or writer, never network). `MailboxPage`/`MailboxCount` with `list: split`
  (`splitID`, `triage`) are one Inbox split tab and its size; `triage` on any other list sets each row's reminder chip
  (`returnedReminderAt`). `SplitCounts` (every tab's unread conversations, then the All tab's, with the Undo overlay), `SplitAssignments`,
  `UnknownCategoryMessages` and `AutoDoneCandidates` complete the set. Each is the port of Swift's `InboxSplitSQL` and
  `SQLiteMailStore+InboxSplits`/`+TriageReads`/`+AutoLabels` SQL. `core/store/sqlite`'s
  `testdata/query-fixture-split-*` pins them row for row against Swift's own answers, and `split-assignment-v1` against
  the SQL.
- **Pure requests** (no store; a reader answers before its file exists): `ValidateInboxSplit` (`InboxSplit.validated`;
  a refusal is in the result), `RuleIndex` (the mute and block indexes over the rules the host holds, and one answer per
  lookup), `MakeMuteRule`, `MakeBlockRules` (Swift's factories: a new `rule_` UUID and whole-second UTC stamps) and
  `NotificationFilterRecord` (the notification extension's record; `notification-record-v1`). They are
  `core/policy/triage`.
- **Calls.** `fixtures/calls-triage.json`. The factories' random IDs are checked by `core/ffi`'s tests instead.

## Definitions (phase 6, P6-u2)

- **Tables.** The user's mail definitions are the core's (phase 6 plan, decision 14): `core_mail_rules` (each rule as
  its canonical `mail_rule.v1` record), `core_mail_rule_status` (`mail_rule_status.v1`), `core_inbox_splits` (each as
  its `inbox_split.v1` record), `core_sender_split_overrides`, `core_reminder_returns` with
  `core_reminder_return_messages`, `core_inbox_notification_policies`, and `core_definitions_import` (the import's
  marker). Schema 10; user content, carried over a schema bump; `PurgeAccountMail` removes an account's rows. The app
  DB's tables stay (import sources) until a later migration drops them.
- **Writes** (call or submit, writer only, never network). `DefinitionWrite{ops}`: 1…256 ops in one transaction, all or
  nothing (`PutMailRule`, `DeleteMailRule`, `PutMailRuleStatus`, `PutInboxSplit`, `DeleteInboxSplit`, `MoveInboxSplit`,
  `SetSenderSplitOverride`, `ClearSenderSplitOverride`, `PutReminderReturn`, `MarkReminderReturnSeen`,
  `SettleReminderAlerts`, `SetNotificationPolicy`), each the port of the Swift write it names; one `changed` flag per
  op, and one `definitionsChanged` change (ids: the families written; a host that doesn't know the kind reloads
  everything). A record or split the core can't keep is `invalid_request`.
- **Import.** `ImportUserRecords{records, notificationPolicies?, markImported?, now?}` copies a Direct device's
  definitions once, in the user-record JSON the Sync Node carries (spec A3: a command, not a migration), each read as
  its Swift decoder reads it: one outcome per record (`imported`, `unchanged`, `invalid`, `unsupportedKind`,
  `unknownAccount`, `missingReturn`). A record replaces a stored one only when newer, so a repeat changes nothing.
- **Read.** `Definitions{parts}` (call or submit, reader or writer): the stored definitions of each part, and
  `importedAt` once the import is marked.
- **Calls.** `fixtures/calls-definitions.json`. `core/store/sqlite`'s `testdata/definitions-app-export.json` is an app
  DB's export in the Swift encoders' bytes.

## User-record sync (phase 6, P6-u1)

- **Engine.** `core/nodeclient/userrecords` is `NodeUserRecordSync` ported: pull after the cursor, the first upload once
  per Node and kind, push the waiting changes (a refused one is dropped), pull again after a push; a different Node or
  a stale cursor starts over; an inactive kind sits out and starts over when it comes back. The re-pull gap is kept
  and pinned (plan decision 14). Its state and outbox are the core's (`core_user_record_*`, schema 12, carried over).
- **Kinds.** The mail kinds (`mail_rule.v1`, `mail_rule_status.v1`, `inbox_split.v1`, `sender_split.v1`,
  `reminder_return.v1`, `reminder_seen.v1`) apply to the definitions (P6-u2); a `DefinitionWrite` that changes a rule,
  split, override or seen time queues its record. `auto_done.v1` is a core kind too: Auto Done's log, queued as the
  core writes it (see Auto Done above). Every other kind is the host's: `SetUserRecordKinds` registers it
  (and sets any kind's activity), `PutUserRecord`/`DeleteUserRecord` queue its changes under the host's operation IDs,
  and `UserRecordChanges` (read) returns its inbox in order: `record`, `reset`, `initialUpload` (answer with
  `PutUserRecord`s, then acknowledge through it) and `acknowledged`. `AckUserRecords` removes what the host handled.
  The host reads its inbox before it queues pending changes. A host kind's inbox gaining entries logs
  `userRecordsChanged` (ids: the kinds).
- **Pass.** `UserRecordSync{nodeAccountID, force?}` (submit only, writer) runs one pass through the Node lane:
  `syncIfDue` (60 s) unless `force`; a local write makes it due. P6-h0's client drives it.
- **Calls.** `fixtures/calls-userrecords.json`; `core/ffi`'s `userrecords_test.go` runs a pass through the ABI
  against `nodetest`, and `internal/acceptance`'s `userrecords_test.go` against a real Node.

## Rows (phase 5, P5-r1)

- **Reads** (call or submit, reader or writer, never network): the Swift store's message, thread, mailbox-copy,
  attachment, seen-intent and count reads (`SQLiteMailStore+MessageReads`, `recordCoreNewMail`).
  - `Messages{ids}`: the stored messages among ids, oldest first, every column (bcc and List-Unsubscribe included).
  - `MessagesQuery{filter, order, limit, after?}` (limit required, 1…1000, since client-runtime C1): the messages a `messagesFilter` picks (`all`, `account`, `thread`, `mailbox`,
    `rfcMessageID`; each kind reads only its own members and refuses the others), by id or oldest first. P5-r6 adds
    the AI inputs' filters here. The Swift methods that used to read fewer columns drop the others themselves.
  - `Threads`, `Memberships{pick, …}` (a message's mailbox copies: `copies`, `first`, `action`, `account`, `exact`,
    `inbox`, `duplicates`, and a mailbox's `mailbox`; each pick is one Swift statement, its ordering included),
    `SeenIntents`, `MessageCounts`, `NotificationMessages` (the notification resolver's keyset pages) and
    `MessageArrivals` (the Mac's new-mail alert facts).
  - Attachment bytes: `AttachmentBytes{messageID, partPath, offset, length}` and `InlineImageParts{messageID,
    maximumBytes}` answer `coreBytes`: up to 64 KiB inline (base64), else a file the core writes directly inside
    `<dataDir>/tmp/` as `<role>-<random>.bin`, which the host reads and deletes (a file never read goes at a later
    open with the role's other leftovers).
  - Unchanged and reused: `Mailboxes`, `ReadThread`, `MessageAccount`, `MessageAttachments`, `FolderUnreadCounts`.
- **Pinned** row for row by `core/store/sqlite`'s `testdata/query-fixture-rows-*`: Swift's own answers over the same rows
  (`core/ffi`'s `TestRowReadsMatchSwiftStoreThroughTheABI`, through `Call`).
- **Calls.** `fixtures/calls-rows.json`.

## Outbox and ownership (phase 5, P5-r4)

- **Reads** (call or submit, reader or writer, never network). `Drafts` (by `ids`, optionally with the messages each
  answers; by `scope`, Swift's `drafts(requiredIDPrefix:…)`; or `ownedBy` an account), `ReplyDraftThreads`,
  `SendRequests` (by `ids`, `ownedBy`, or `all`), `DirectSendIntents` (one revision's, or an account's unsettled ones),
  `MessageOwners` (the stored facts audit, operation and artifact ownership and the change log's follow-ups decide by:
  messages with their memberships, threads, labels and conversation keys) and `AccountDeletionFacts` (what
  `LocalAccountDeletion.makePlan` reads, in one read transaction). Payloads come back as stored, in either encoding;
  the Swift logic composes the facts. A request with several selectors names exactly one (`invalid_request` otherwise).
  Each is the port of the Swift store's SQL; `core/store/sqlite`'s `testdata/query-fixture-outbox-*` pins them
  against Swift's own answers. A draft row also names the draft's `revision` (#77; core-only, so the capture's
  rows read 0): a composer restoring a draft names it as its first save's `SaveDraft.baseRevision`.
- **Calls.** `fixtures/calls-outbox.json` (`drafts-ids-revision`, `drafts-scope-revision`: the revision a restored composer's first save names).

## AI inputs (phase 5, P5-r6)

- **Reads** (call or submit, reader or writer, never network): the core half of the Swift store's Smart Inbox, Ask Mail
  and Auto Draft reads (`SQLiteMailStore+SmartInboxReads`, `+AutoDrafts`; plan decision 12). The host reads the app
  DB's half itself (the Smart Inbox policy, the saved Auto Drafts and attempts, the accounts) and passes it in or
  applies it after.
  - `SmartInboxInputs{accountID?, since?, messageID?}`: classification inputs by id; a body's first 16,384 code points
    with `bodyTextTruncated` (the host reads the whole body when the cut could change a 3,000-character excerpt), and a
    blank body's HTML (first 65,536). `SmartInboxLabelState{labelIDs, messageID?}`: label scopes, exclusions and the
    message's Smart Inbox labels for applying a classification.
  - `ConversationReference{messageID | threadID}`: the thread an AI conversation reference names, and its owner.
  - `KnowledgeMailboxes{accountID?}`, `KnowledgeCounts{knowledge, accountID?}`: Ask Mail's filter
    (`knowledgeSelection`: S1's `knowledgeFilter` plus the Trash and Junk mailboxes the host judged with
    `MailMailboxFilter.isTrashOrJunk`, which stays Swift's).
  - `MessagesQuery` gains filters `owned` (accountMessageIDs), `conversation` (conversationMessages, before the host's
    key check) and `knowledge` (filteredMailMessages), orders `newestFirst` and `sentAt`, and with `Messages` a
    `bodies` member: false answers each body empty and no HTML, for callers that read metadata only
    (`MessageRepository.messagesWithoutBodies`).
  - `AutoDraftCandidates{since}`, `AutoDraftFacts{messageID}`, `AutoDraftMarkers{drafts}`: the stored half of the
    Auto Draft reads; the host drops drafted and attempted messages, adds the account address, dismissal, split and
    mute rules.
- **Pinned** by `core/store/sqlite`'s `testdata/query-fixture-ai-*`: Swift's statements' answers over the same rows,
  each case a request and its result (`core/ffi`'s `TestAIReadsMatchSwiftStoreThroughTheABI`, through `Call`).
- **Calls.** `fixtures/calls-ai.json`.

## Labels and rule bookkeeping (phase 5, P5-r3)

- **Reads** (call or submit, reader or writer, never network) over the core's label, assignment, exclusion, Auto Done
  and rule tables. The app DB's rules, rule runs and user-record bookkeeping stay with the host, which joins them with
  these rows (plan decision 6).
  - `Labels` (the catalog: `ids`, `effectiveFor`, `order` scope or title, each row with `normalizedTitle` and
    `synced`); `LabelAssignments` (by `messageIDs`, `labelID` and/or `ruleID`, at least one; with `messageIDs`, each
    stored message's label account); `LabelUsage` (the label sheets' counts; `scopeMessages` counts the scope's mail,
    so the host submits it).
  - `RuleActions` (a message's rule holds and whether each was released); `RuleRunItems` (a run's items, optionally
    by state, with the state of each core job they queued); `RuleCandidates` (a rule run's candidates, a page of at
    most 1000 at a time after a `(sentAt, id)` cursor).
  - `AutoDoneLog`, `AutoDoneConversation` (one conversation's Auto Done checks; takes `triageContext` for the
    account addresses and the senders pinned to Important) and `MessagesInTrashOrSpam`.
  - Each is the port of the `SQLiteMailStore+LabelReads`/`+AutoLabels`/`+UserRecordSync`/`+MailRuleSync` SQL.
    `core/store/sqlite`'s `testdata/query-fixture-labels-*` pins them row for row against Swift's own answers.
- **Calls.** `fixtures/calls-labels.json`.

## Sync state (phase 5, P5-r5)

- **Reads** (call or submit, reader or writer). `SyncPreferences` is an account's `sync_preferences` row (absent without
  one) and its mailbox modes; `SyncStatus` is, per requested account, its `mailbox_sync_state` rows, when its source
  last changed mode and when its Node mirror bootstrap last moved. The sources are `MailSources`. All answer rows as
  stored: Swift keeps its defaults (no row), the recent-message limit's clamp, an unknown mode (dropped) or phase
  (`failed`), and the first-sync and progress rules. `core/store/sqlite`'s `testdata/query-fixture-sync-state-*` pins
  the rows against the statements Swift ran, and `SyncStateCoreReadsTests` the store's answers through a real core.
- **Calls.** `fixtures/calls-sync-state.json`.
- **Health and activity** (docs/plans/2026-11-20-sync-priority-and-health.md). Each `AccountSyncState` also carries
  the device sync engine's `health` of the account's passes (`ok`, `retrying`: a transient failure the core retries
  quietly, `failing`: one to show, with `problem`, a user-facing `reason` and the `action` that fixes it) and the
  running pass's `activity` (the mailbox, and whether it checks, downloads or reads history). The engine keeps them in
  `core_store_meta`, so a reader core answers the writer's. A `SyncNow`, `HistoricalSync` or `RunFor` whose failure
  the engine retries quietly answers `Accepted`: the health says retrying. Case: `response-sync-status-health`
  (messages.json).

## Lists (phase 5, P5-r2)

- **Reads** (call or submit, reader or writer, never network). Every list the apps show and the selections built on
  them come from the core; the scope, accounts, sources and the reminder returns stay with the host, which passes them.
  - `MailboxPage` gains the lists `label` (`labelID`: one row per conversation, its newest labelled message, outside
    Trash and Junk as `MailMailboxFilter.isTrashOrJunk` judges with P5-r3's `\Trash` rule), `muted` (`roots`: the
    conversations whose Message-ID, In-Reply-To or References name a muted root), `contact` (`address`,
    `ownAddresses`: the Contact pane's conversations) and `smartInbox` (every live message by id; `accounts.all`
    only). `MailboxCount` counts none of them.
  - `MailboxMessageIDs` (a folder's message IDs), `InboxOlderThan` (Get Me To Zero's selection, with each message's
    conversation key), `Correspondents` (the correspondents' scan; the host's collector turns it into people),
    `ConversationSiblings` (what a removal takes along; the host's Sync Node copy check runs after) and
    `UnsubscribeCandidates` (Unsubscribe's Inbox mail).
  - `MessagesQuery` gains the filter `attachmentsFrom` (`sender`, `accountIDs`): the Contact pane's attachment
    messages.
  - Each is the port of the `SQLiteMailStore+ListReads`/`+GetMeToZero`/`+ListUnsubscribe`/`+AutoLabels` SQL;
    `core/store/sqlite`'s `testdata/query-fixture-lists-*` pins them row for row against Swift's own answers
    (`core/ffi`'s `TestListReadsMatchSwiftStoreThroughTheABI`, on a writer and a reader).
- **Calls.** `fixtures/calls-lists.json`.

## The Node host ports (phase 6, P6-a)

- **Custody stays with the host** (phase 6 plan, decision 3). The core's Node client will speak HTTPS itself, and
  asks its host for each custody step of the device's Node session through host requests: `NodeSessionCheck`
  (admission, binding, endpoint, client ID), `NodeSessionBindClient`, `NodeSessionPrepare` (reserve the next
  sequence, sign the `Plainpost.NodeRequest.v1` transcript, persist a delta or mutation body where the Keychain
  record does; answers the header, the reservation and the signed-request digest), `NodeSessionSettle` (one outcome:
  `commit{retainMutation}`, digest-fenced `rollback`, `fastForward{nodeLastSequence}`, `uncertain`, `clearRetained`,
  `abandonLostBody`, `terminal`), `NodeSessionPending`, `NodeSessionSignOperation` (the authority epoch is an
  argument) and `NodeSessionLease`/`NodeSessionRelease` (the exclusive custody lease; held by join or recovery, it
  makes `NodeSessionPrepare` answer `laneSuspended`). A refused step answers its `nodeSessionRefusal` and changes
  nothing. The apps answer them with `CoreNodeSessionHost` (PlainpostCoreNodeStore) over `NodeSessionCustody`.
- **Account facts** (decision 5). An account's unresolved delivery jobs, a deletion under way, its Sent mailbox and
  its Drafts path are the core's own since CR-5 (`core_jobs`, `core_account_deletions`, `core_accounts`,
  `mailboxes`); the `NodeHostFacts` host request that asked the app DB is gone.
- The core checks each answer the way its lane relies on it (`core/ffi/host_node_session.go`): a malformed one is
  `host_failed`. No core path asks these yet; `DebugNodeHost` (debugHooks, submit only, writer only) sends one and
  answers the checked result, which is how the Swift `CoreNodeSessionHostTests` drive them through the bridge.
- **Calls.** `fixtures/calls-node-session.json`.

## The mail intent router (phase 6, P6-r1)

- **Submits** (submit only, writer only; a reader core is `forbidden`). `PerformMailIntent` (`messageID`, `intent`:
  `mark_read`, `mark_unread`, `archive`, `delete`, `flag`, `unflag` or `move`; `folder`, a move's folder or an
  archive's destination; `operationID`) and `SaveNodeDraft` (`draftID`, `operationID`, `sendLater{baseRevision,
  carriesMarkdown}`) journal and dispatch a Node-backed account's change through the writer core's MailIntentRouter
  (`core/nodeclient/router`, decisions 4 and 5): to the account's Sync Node in node mode, Direct through the device
  engine in fallback. Both answer `MailIntentDispatch` (`operationID`, `route`, `state`, `outcome`: `confirmed`,
  `waitingForNode`, `uncertain` or `failed`; `failure`, `detail`, `savedRevision`). Until the host attaches the Node
  client (P6-h0) a node-mode change stays `pending` (`waitingForNode`).
- **Errors.** A malformed change (a move without a folder, a folder on another intent) is `invalid_request`; a
  pure Direct account's draft is `store_refused` (`generationConflict`, the reverse of `MailboxAction`'s), while its
  message change goes the router's Direct route (client-runtime A2); no such message or draft is `not_found`; a send
  already queued is `already_submitted`.
- **Restart recovery** runs once when the writer core opens, its cutoff the open time: a `dispatching(node)` row last
  written before it becomes `uncertain`.
- **Calls.** `fixtures/calls-intents.json`.

## Intents, undo and cancel (client-runtime A4, #34)

Design: `docs/plans/2026-11-19-client-runtime-design.md`, sections 2.5 and 6; owner decisions O1 b, O2 b, O3 b.

- **Store first.** `MailboxAction` with `operationID`, `undoWindowMs` (0…600000) or `undoTitle` goes through the
  router as `PerformMailIntent` does, on a Direct or a Node-backed account: journaled and shown in one write, leaving
  once its undo window is over, with an undo entry when `undoTitle` is given. It answers `MailIntentDispatch` with
  `notBefore` (while the window is open) and `undoEntryID`. Spam and Not Spam journal a move to the account's Junk or
  Inbox. `deletePermanently` stays provider first and answers `MailboxActionResult` (D8). Without those members a
  `MailboxAction` runs provider first as before, until the apps move (A5).
- **Requests.** `CancelMailIntent{operationID}` (call or submit, writer only) cancels a change that hasn't begun
  leaving: `MailIntentDispatch`, outcome `cancelled`. `Undo{entryID, actor, context?}` (submit only, writer only) cancels or
  inverts each change of an entry, as `actor`, whoever pressed Undo (see the action contract below): `UndoResult{steps[{operationID, undoneBy: cancel | inverse, inverseOperationID?}]}`.
  `UndoStack{scope?}` (a read, any role) lists a stack newest first: `UndoStackResult{entries[{id, title, state:
  open | undone | expired, createdAt, expiresAt, operationIDs}]}`, at most 20, each open 10 minutes.
- **Outcomes.** `MailIntentDispatch.outcome` gains `cancelled` and `withdrawn` (A2's failed rows with a withdrawal)
  and reserves `waitingForApproval` for agent-actions slice 5 (a change held for a person's approval, not one queued
  in its window); no request answers it yet. `mailIntentRecord` carries `notBefore` and `withdrawal`.
- **Events.** A router write a request or a background pass makes is followed by `MailboxChanged` for its accounts.
  `MailIntentEnded{accountID, dispatch}` reports a change a pass ended outside its request (its window or back-off
  ended, a restart's verification read), so the app can show its notice ("Couldn't move to X: the folder no longer
  exists.").
- **Errors.** `not_cancellable` (begun, ended, or unknown), `undo_expired`, `already_undone`; an unknown entry is
  `not_found`; an operation ID is a canonical lowercase UUID, else `invalid_request`.
- **Calls.** `fixtures/calls-intents.json`; seeded cases in `core/ffi/submit_undo_test.go`.

## The action contract (agent-actions slice 5, #27, #28)

Design: `docs/plans/2026-11-19-agent-actions-design.md`, sections 2, 3.1 and 4; the actions and their rules are
`Protocol/mail-actions-v1`; the executor is `Services/PlainpostGo/core/actions`.

- **`ActionCatalog{accountIDs?}`** (a read, any role; at most 64 accounts) answers `ActionCatalogResult{entries,
  accounts}`: mail-actions-v1's catalogue entry for entry, and per account its `route` (`direct`, `node`, `fallback`)
  and the whole actions it can't perform (`no_trash_folder`, `no_junk_folder`, only for a Direct account whose
  folders are synced).
- **`ReadAction{action, actor, context}`** (a read, any role): this build has no read action, so every action
  is `invalid_request` before a store is used (slices 6 and 10 add them).
- **`PerformAction{action, actor, context, approval?, idempotencyKey, undoWindowMs?, undoTitle?, grantID?,
  signature?}`** (submit only, writer only). An outside agent names `grantID` and signs the request ("Agent grants"
  below); the retired `grant` object is `invalid_request` here and in `ReadAction`. `action` is mail-actions-v1's (a cross-family `$ref`). One path for every caller: Validate
  (`invalid_request` with the reason and field), the targets read before anything changes, one
  `actionpolicy.Decide`, the confirmation, the inverse per account from the recorded state, then the router (a
  placement, the star, read state; Direct or Node chosen in the core) or the store (a label). A target the router or
  the folders refuse fails on its own; no stored target at all is `not_found`. Answers `ActionResult{actionID,
  status, verdict, reason?, card?, confirmationToken?, confirmationExpiresAt?, targets, undo?, leavesAt?, untrusted}`.
- **Confirmation.** `confirm` answers `needsConfirmation` with the card and a token: base64url of its expiry and an
  HMAC-SHA256 under a key the core makes once per process, over the proposed action and the actor (origin, surface,
  runID), valid 10 minutes. The app's executor re-submits the same request with `approval{confirmationToken,
  selection?}`; a selection is a subset of the proposed targets and the change runs on it alone. A token approves
  once: the first run spends it for its `idempotencyKey` (`action_tokens`, schema 22), which is then bound to the
  selection it ran; another key presenting it, or the same key with another selection, is `confirmation_invalid`
  (the same request may retry). Denials: `confirmation_invalid`, `confirmation_expired`, `selection_not_subset`. A
  token from before the core restarted is `confirmation_invalid`: `CoreMailActions.approve` proposes the action again
  for a fresh card instead of showing an error. A model or an outside caller never sees a
  token: the Mac app may send `PerformAction` only as a person (`ui`, `shortcut`) or Ask Mail (`agent_chat`), with no
  grant (`PlainpostCoreRequestPolicy`); the CLI, MCP and the Local API are not admitted until slices 7 and 8.
- **Queue.** A `queue` verdict (an unattended run, an outside caller over its limits) is held in the approval queue
  ("The approval queue" below): answered `waitingForApproval` with `approvalID` and `approvalExpiresAt`, nothing
  changed. `MailIntentDispatch.waitingForApproval` stays reserved for a routed change: a held one never reaches the
  router before a person approves it.
- **Trash.** A move is a trash for the policy when its destination is the account's Trash as the device's delete reads
  it (`\Trash`, else a Trash name such as "Deleted Items", over the cached mailboxes), and on an account with no
  cached mailboxes (nothing is known): an agent's such move asks.
- **Undo.** `undo.actions` are the inverses (mail-actions-v1 Inverse; each is a `PerformAction` of its own) and
  `undo.expiresAt` the entry's window; an account that lacks a role folder its inverse needs is left out and named in
  `undo.skippedAccountIDs`. `Undo{entryID, actor, context?}` runs as whoever pressed Undo, never the entry's actor:
  each inverse is decided as an action of that actor (context absent: attended, and tainted unless a person) before
  anything is undone (`forbidden` with the reason otherwise), and journaled with that actor. The Mac channel admits
  `Undo` from the app only, as a person or Ask Mail; the CLI has no Undo. An undo entry takes only its own actor's
  changes. With `undoTitle` every routed target joins one undo entry (`undo.undoEntryID`,
  `Undo` takes it), so a bulk action is one stack entry; a label has no entry. A queued change hides its message
  (marked deleted, its folder kept) until it settles: such a message is still a target, so a re-submit or an inverse
  inside the window finds it.
- **Idempotency.** `idempotencyKey` is a canonical lowercase UUID; each target's operation ID and the entry's ID derive
  from it, so a re-submit of the same key journals nothing twice and answers the same targets. A key is bound to the
  first action it ran (`action_requests`, schema 22: the SHA-256 of the action as executed and its actor), kept 30
  days: the same key with another action, selection or actor is `invalid_request` and changes nothing.
- **Source generations (#75).** `expectedSources[{accountID, generation}]` (at most 64, one per account) names the
  generation the caller read each target account's source at; a stored target's account at another one refuses the
  whole request before the decision (`store_refused`, `generationConflict`), nothing run, as `MailboxAction`'s
  `expectedSourceGeneration` did. An account no stored target is on isn't checked; an account it doesn't name isn't
  fenced. The apps send what their lists read (`PersonMailActions`); the iPhone's own pre-check is gone.
- **A target's failure** carries `failureCode`, the core error code that target alone was refused with (`mail_refused`
  for words the person reads, such as a missing Junk folder, the message left as it was; `store_refused` when its
  source moved on; `node_unavailable`, `provider_failure` and the rest as a request's): the apps patch that row back
  and read the list again only for a source change.
- **Labels.** A label write is fenced on the account source read before the decision (`generationConflict` after a
  flip), as `SetMessageLabel` is; it records no actor yet (no activity log until TF-14).
- **`DebugMailActionVector{file, input}`** (debugHooks; call or submit, either role) answers one mail-actions-v1 case
  through `actionpolicy.CaseExpect`: the family's Swift reader.
- **Calls.** `fixtures/calls-actions.json` (the call readers take `anyNumbers`, dotted paths to members that are times);
  the round trips in `core/ffi/submit_actions_test.go` and `core/actions/actions_test.go`.

## Agent grants (agent-actions slice 7, #27, #28, #48)

Design: `docs/plans/2026-11-19-agent-actions-design.md` §8 (owner decision 2026-11-21) and team-foundations §2.5's
`agent-grant.v1`; the code is `Services/PlainpostGo/core/agentgrants` (rules, transcript), `core/actions`
(`authenticate`) and the store's `agent_grants` (schema 24). An MCP client holds a P-256 key the CLI made for it; a
person approves the client (its label and public key) in the Mac app's Settings, which issues a grant. The grant is the
core's only agent principal: every request an outside agent sends is signed with its key and names it.

- **`IssueAgentGrant{idempotencyKey, label, clientName, agentKey, capabilities, allMailboxes, logicalMailboxIDs?,
  notBefore?, expiresAt, issuedBy}`** (call or submit, writer only) answers `AgentGrantResult{grant}`. The grant ID derives from
  the key (`plainpost.agent-grant` and the key, as operation IDs do), so a retry answers the stored grant and the key
  with other members is `invalid_request`. `issuedBy` is a person (`human`). `agentKey` is SEC1 uncompressed (65
  bytes), unpadded base64url, a point on P-256. `capabilities` ⊆ {read, draft, change, send, erase}, at least one:
  trust changes, grants, a tenant's erase, export and credentials are no class, so no grant holds them.
  The scope is explicit: `allMailboxes` true covers every mailbox (no list), false only `logicalMailboxIDs` (at least
  one; until #23 a mailbox is an account ID), so a missing or `null` list never widens a grant. `notBefore` (default now) <
  `expiresAt`, now < `expiresAt` ≤ now + 90 days. One grant in force per key (revoke it to grant the key again), at
  most 32 in force; a grant that ended more than 90 days ago is dropped at the next issue.
- **`RevokeAgentGrant{grantID, revokedBy}`** (call or submit, writer only): void from now on, `revokedBy` a person;
  a second revoke answers the first. `not_found` for an unknown ID.
- **`AgentGrants{}`** (a read, any role) answers `AgentGrantsResult{grants}`, newest first, each with `state` at the
  core's clock (`active`, `not_yet_valid`, `expired`, `revoked`) and `lastUsedAt` (when a request signed by its key
  was last accepted, its sequence claimed, whatever the policy then decided).
- **Admission.** The three are the app's alone (`"app"` without `"cli"`: in `CoreAPIV1.appAdmission`, never
  `cliAdmission`): the Mac app's service admits them from the app's connection only, so no agent issues or revokes its
  own grant. The CLI reads them on its own reader core (`AgentGrants` is a read), as `mcp serve` does to check its
  client's grant, and the Mac app on its own for the browser extension's Local API (agent-actions design, section 16).
  The browser extension's native host is admitted `PerformAction` alone (`"browser_host"`:
  `CoreAPIV1.browserHostAdmission`), only as `{agent, local_api}`, signed under its grant.
- **A signed `PerformAction`.** The actor is an outside agent (origin `agent`, surface `mcp`, `cli` or `local_api`)
  and the request names `grantID` and `signature{sequence, issuedAt, value}`; it carries no `approval` (an outside
  agent never gets a card) and its actor no `grantID`. The core loads the grant (`forbidden` if none), checks
  `issuedAt` is within 5 minutes of its clock and the signature is the grant key's (`forbidden` otherwise), and
  records `sequence` as the grant's last, which it must be above (`forbidden`: a request runs once), all before a
  target is read. Each `forbidden` says why in the error's `agentRefusal`: `unknown_grant`, `bad_signature`,
  `issued_at_skew`, `sequence_replayed`; the last two are the client's to fix by signing the same request again
  (the CLI does once), the first two need the person. The grant the policy reads is the row as of that claim, so a revoke that commits first denies. Then
  the actor is `{origin, surface, runID?, grantID}` (journaled so, and bound to the idempotency
  key), the run is tainted, and the policy decides with the grant (`denied` with `grant_revoked`, `grant_expired`,
  `grant_not_yet_valid`, `grant_mailbox`, `capability_not_granted`; the outside agent's row otherwise: a change of at
  most 25 targets runs, more, a send or an erase is a queue verdict answered `denied`). A retry signs again with a new
  sequence and the same idempotency key, and answers the same targets. Its undo entry is titled with the grant's
  label, then the client's `undoTitle` or the action's ID; a `mail.mark_read` on `local_api` (the browser extension's
  read state on open) makes none, as the person's open makes none, so the stack keeps the person's last change.
- **The transcript.** `value` is the P-256 ECDSA signature (r ‖ s, 64 bytes, unpadded base64url) over SHA-256 of
  `Plainpost.CoreAgentRequest.v1`'s transcript: node-session-v1's framing (each field a four-byte big-endian length,
  then its bytes) of (1) `Plainpost.CoreAgentRequest.v1`, (2) the version, two bytes, 1, (3) the grant ID's 16 bytes,
  (4) the sequence, eight bytes big-endian, (5) the request's kind (`PerformAction`), (6) the SHA-256 of the request's
  canonical JSON without its `signature` member (RFC 8785: members sorted by UTF-16 code units, no whitespace, only
  JSON's required escapes, `\u00xx` lowercase; integers only, within ±(2^53 - 1)), (7) `issuedAt`, RFC 3339 UTC in
  whole seconds. The body is the request as the core decodes it: a signer omits an absent member rather than writing
  `null` (the core's digest has no `null` members), and writes integers as integers. It is the Node's device request transcript with the grant in place of the client and the request's
  kind and body in place of the HTTP target, under a domain of its own, so a local grant's signature never passes as
  a Node one (`Plainpost.NodeAgentRequest.v1`) or a device's, and the reverse. Replay: the per-grant sequence (each
  request one above the last accepted, gaps allowed; durable, carried over a bump), with `issuedAt`'s window bounding
  how long a signed request kept back stays usable.
- **`DebugActionClock{now?}`** and **`DebugSeedAgentGrantSequence{grantID, lastSequence}`** (debugHooks): the clock
  the executor and the grants read, and a grant's last sequence, for the call vectors.
- **Vectors.** `fixtures/calls-agent-grants.json` (issue, list, revoke; a signed request allowed; forged, foreign
  domain, stale, unknown, expired, revoked, replayed, out of scope and class refusals); `fixtures/agent-requests.json`
  (the canonical body, digest, transcript and signatures; Go `core/agentgrants`, pending on Swift until the CLI's
  signer). Round trips: `core/ffi/submit_agent_grants_test.go`, `core/actions/security_grant_test.go`.

## The approval queue (agent-actions #71)

Design: `docs/plans/2026-11-19-agent-actions-design.md` §4.2's queue verdict and §14 (as built); the state machine is
`Services/PlainpostGo/core/actions/approvals.go` over the store's `action_approvals` (schema 26, durable, carried over).

- **Hold.** A `PerformAction` whose decision is `queue` (and that carries no card approval) is journaled, not run:
  the action as proposed, its actor (with `grantID` and `runID`), its context and `expectedSources`, the policy's
  reason and card, the targets' accounts, the undo title and window, the grant's label, `createdAt`, `expiresAt`
  (24 hours, a send request's lifetime). The approval ID derives from the idempotency key
  (`plainpost.action.approval` and the key, as operation IDs do), so a retry (an outside agent signs it again at a
  new sequence) holds it once; the key with another action, actor or context is `invalid_request`. An identical
  proposal (the same owner and action) while one waits is that one: its key joins it (`action_approval_keys`), so an
  agent repeating its call makes no second card. A retry of a held request answers the record's answer, never holds
  or runs it again: `waitingForApproval` while it waits (and while an approved run hasn't finished), the run's
  `ActionResult` once approved, `denied` with `approval_denied`, `approval_expired` or the refusal. At most 25 wait per
  owner (a grant, or the app's own runner), so one client at its bound holds no more while others can, and 200 in
  all: past that the change is `denied`, `approval_queue_full`.
- **`ActionApprovals{approvalIDs?, states?, limit?}`** (a read, any role; the app's alone on the core channel) answers
  `ActionApprovalsResult{approvals}` newest first, each `actionApprovalRecord` with its `state` at the core's clock:
  `waiting`, `approved` (with the run's `result`; without one the run didn't finish, and the apps list it to approve
  again), `denied`, `expired` (a waiting one past `expiresAt` reads expired
  before any write), `refused` (with its `refusal`). Answered and expired records are dropped 30 days on, at the next
  hold. Each record is answered as its card: `targets` (the stored targets' subjects and senders, third-party text),
  `labelTitle` (a label action's label) and `destinationPath` (a move's folder, split on the account's own delimiter
  as its cached mailbox gives it), read when listed. The MCP server's `email.approval_status` reads its own client's by
  ID on the CLI's reader core.
- **`AnswerActionApproval{approvalID, answer, answeredBy, selection?}`** (submit only, writer only; the app's alone):
  `answeredBy` is a person (`human` on `ui` or `shortcut`), anything else `forbidden` before a record is read.
  `deny` drops it. `approve` decides it again now, for its proposer (actor, grant as stored now, context) on the
  targets as they are now, the person's answer standing for a `confirm` or `queue` verdict: a `deny` (grant revoked,
  ended or narrowed, `capability_not_granted`, `grant_mailbox`), no target stored (`no_targets`) or an
  `expectedSources` generation moved on (`source_changed`) is `refused`, nothing run; otherwise it runs through the
  executor under its run key, an HMAC of the approval under the executor's secret key written with the approval (no
  caller can predict the key and claim it with another action first; a retry after a restart runs under the same
  one), so its journal rows and undo entry are the same however often the answer is retried, journaled with the
  proposer's actor and titled `Approved: ` and the held undo title (`Approved: Claude Desktop: mail.archive`; the
  approving person is the record's `answeredBy`), and the record keeps its `ActionResult`, once. The expiry is read at
  the answer's write: a change that expired while it was decided again answers `expired`. One answer per approval
  runs at a time: two approvals at once run it once. A grant the run can't read is `store_unavailable` (nothing ran,
  the record stays approved without a result: approve again), not a refusal. `selection` is a non-empty subset of the proposed targets
  (`invalid_request` otherwise: an approval never widens what was proposed). An expired record answers `expired`.
  The same answer again answers the record as it stands (an approved one without its result runs again, decided
  again first); another answer is `invalid_request`. Answers `ActionApprovalAnswerResult{approval}`.
- **Events.** Every queue write logs an `approvalChanged` change (ids: approval IDs) in its transaction, and the
  request announces `MailboxChanged` for the held change's accounts, so each host replays the log: Swift maps the kind
  to the `operations` scope, which reloads both apps' approval queue (the send queue's signal). `ChangeSetSince`
  names nothing for it (`kinds` only).
- **Calls.** `fixtures/calls-approvals.json` (the empty queue, the bounds, the refusals before a record is read);
  `perform-action-unattended-tainted-waits` (calls-actions.json) holds one; `change-set-approval-changed-names-nothing`
  (calls-changes.json). Round trips: `core/ffi/submit_approvals_test.go` (hold, list, approve on a selection, the same
  answer again, deny, expiry, a restart, a grant revoked before the approval, the bounds, the card), the executor's
  `core/actions/approvals_test.go` (a pre-claimed run key, a failed run retried, a retried request, an expiry during
  the re-decision, two approvals at once, an identical proposal, an unreadable grant) and the store's
  `TestActionApprovalsHoldAnswerAndExpire`.

## Change sets (client-runtime B1, #35)

Design: `docs/plans/2026-11-19-client-runtime-design.md`, section 3.2 items 1 and 2.

- **Entries.** `coreChange` gains `accountIDs` and `threadIDs` (absent: none), the accounts and threads the change
  touched as its transaction saw them: a mail kind's are its stored messages' (a rethread's also the thread it left),
  `accounts`' and `sourceChanged`'s the accounts, a draft kind's the drafts' owners, `intentChanged`'s and
  `operations`' the journal rows' accounts and their messages' threads. An entry over 500 ids logs `ids: []`, none of
  either, and `overflow: true`: a reader reloads its kind's scope.
- **`intentChanged`.** Every mail intent journal write logs one with its operation IDs, beside its message's
  `mailbox` entry: the `operations` scope (Swift's replay maps it there).
- **`ChangeSetSince{seq, limit}`** (1…1000 entries; call or submit, any role) answers the entries after seq reduced
  by ID, as the store holds them when read: `ChangeSetSinceResult{epoch, throughSeq, more, reset, unnamed, accounts,
  conversations[{threadID, accountID?, change: upsert | remove}], messages[{messageID, accountID?, threadID?,
  change}], drafts, labels, intents, kinds, oldestCreated?, newestCreated?}`. The rules are `MailChangeSet`'s; the
  schema's comment lists them. `reset`: the entries after seq were trimmed, or seq is past the log's end. A set naming
  over 5000 messages or conversations names neither and unnames `mailbox`.
- **`DebugSeedChanges{messages?, changes?}`** (debugHooks; writer only) seeds messages and appends changes through the
  writers' own append, for the vectors. The call fixtures' `input.before` sends seeding requests first.
- **Calls.** `fixtures/calls-changes.json`; a journaled intent and a reader core in `core/ffi/changes_test.go`; the
  real writers' entries, the bounds and G6 in `core/store/sqlite/change_set_test.go`.

## Conversation rows and cursors (client-runtime C1, #32)

Design: `docs/plans/2026-11-19-client-runtime-design.md`, section 4.2 items 1 and 5.

- **`MailboxRows{query, after?}`** (call or submit, any role) answers `MailboxRowsResult{rows, next?}`: one page of a
  list's conversation rows, Swift's `MessageRowModel.threadedRows` in the core. The lists are `mailbox`, `folder`,
  `flagged`, `sent`, `done`, `split` and (C3) `label`, `muted` and `contact`; `smartInbox` is `invalid_request`.
  `query.limit` is the page's rows, 1…1000 (the apps' page is 200). The schema's comment says what each
  `conversationRow` member is.
- **Label, muted and contact (C3,** `docs/plans/2026-11-21-core-api-cursors-design.md`**).** Their statements keep one
  message per conversation, the newest matching one; on `MailboxRows` they rank it under the grouping key below (not
  `MailboxPage`'s account and thread), so a page is one statement and needs no read of the members. A row speaks for
  that message alone (`threadMessageCount` 1, its own unread state and labels), as the apps' rows of these lists do
  (`DoneMailbox.rows`). The keyset, order and cursors are the other lists'. `mailboxQuery.accountRoots`
  (`[{accountID, roots}]`, muted only, instead of `roots`) keeps each account's mutes to its own mail, as the apps'
  one read per account did; `roots` and `accountRoots` together are `invalid_request`. These statements compute their
  candidates in full on every read, so page N costs page 1, which costs what `MailboxPage` does (30,000 messages,
  `TestPerConversationRowsPageTime`: a label of about 2,000 conversations 66-71 ms a page of 200, where re-reading
  9 pages from zero takes 78 ms; 400 muted roots 106-114 ms a page of 40, 145 ms re-read; a contact 4.6-5 ms).
  `DebugSeedMailbox.labelAssignments` seeds a label for the vectors.
- **By message and by newest (#97,** `docs/plans/2026-11-21-core-api-cursors-design.md` **section 7).**
  `MailboxRows.grouping` says what a row is: `conversation` (absent: the rows above), `message` (mailbox, folder,
  flagged, sent and split: each message of the list is its own row, as the apps list Sent, an account's folder and an
  account's Inbox split tab) or `newest` (mailbox, folder, flagged, sent: each conversation's newest message in the
  list). Such a row speaks for its message alone (count 1, its own unread state, labels and chip; a split's message
  carries its conversation's return, and a split by message lists the returns first on every tab, as `MailboxPage`'s
  split does). The keyset, order and cursors are the other lists'; the grouping is part of the cursor's query (a
  `conversation` one keeps C1's digest). Starred is `{list: flagged, excludedPaths}` by `newest`:
  `mailboxQuery.excludedPaths` (`[{accountID, paths}]`, flagged only, on `MailboxPage` too) leaves out a message
  whose own path is one of its account's paths (ASCII case-insensitively), the Trash and Junk folders the host
  judges by `MailboxDirectoryModel.role`, so the core doesn't re-judge folder roles. The apps name every path the
  account has a folder or mail in whose role is Trash or Junk (`InboxProjectionRepository.starredExcludedPaths`), so a
  path differing from its folder's only in non-ASCII case is named itself and Swift's Unicode rule holds. Any other list with `message` or
  `newest`, or `excludedPaths` on another list, is `invalid_request`. `MailboxCount{list: flagged, excludedPaths}` is
  the Starred list's size (#108): its conversations, the rows `newest` lists, counted from the messages' thread, ID and
  subject without paging them. Cost (30,000 messages, page 9 of 200 from its
  cursor against `MailboxPage` with limit 1800, `TestPerMessageRowsPageTime`): Sent 3.0 against 28.7 ms, a folder 2.5
  against 20.1, Starred 4.0 against 11.1 (before Swift's grouping), an account's split 47 against 65 (it ranks the
  Inbox per page).
- **Grouping.** Swift's key: the thread ID, a legacy `thr_uid_` thread's normalized subject, a message without a thread
  on its own; the account is not part of it (a store the core threads gives each account its own thread IDs). A row
  counts the conversation's messages in the whole list, not just this page's.
- **Order.** Newest first by the row's newest message (none last), the lesser id first among equal times; the Important
  split lists rows with a returned reminder first, the latest return first. A row's `returnedReminderAt` comes from
  `query.triage`'s returns, else from the stored ones, on every list.
- **Cursors.** `next` is present when another row follows (an exact fit has none). It is opaque: base64url of a JSON
  payload and its HMAC-SHA256 under the file's cursor key (`search_cursor_key`, domain-separated), carrying the
  boundary (the page's last row's newest message's sent time and id, and in Important its return), a digest of the
  query without `limit` and `triage.now`, and the change log's seq when the page was read. A cursor of another query,
  of another file (a reset makes a new key), of a page read before any later write, or one that doesn't authenticate,
  answers `stale_cursor` (new in `coreErrorCode`): read page 1 again.
- **Cost.** A date list's page walks its messages from the cursor with a range of the date index and reads its
  conversations' messages by thread (`messages_thread_id`), so page N costs page 1's: on a 30,000-message store with
  about 6,700 Inbox conversations, 7-14 ms per 200-row page for pages 1-25 on a loaded Linux worker
  (`TestRowsPageTimeIsFlat`), where re-reading the list from zero as "load more" does today takes 70 ms by page 25. A
  split tab ranks the whole Inbox for every page, as `MailboxPage` does: flat but at the Inbox's cost (70-102 ms there).
- **`MessagesQuery.limit`** is required, 1…1000 (it was optional, meaning all: the 501 MB reply). `after` and
  `MessagesResult.next` page through the rest the same way, without the seq: a write between pages doesn't make the
  cursor stale, the next page starts after the last message in order. The Swift readers that want every message
  follow `next` (`CoreReadClient.messagesQueryPages`).
- **`DebugSeedMailbox{messages}`** (debugHooks; writer only) seeds wire `mailboxListMessage`s with a copy in their
  path, a thread row, a Message-ID and, for `returnedReminderAt`, an unseen return, then logs one `mailboxChanged`.
- **Calls.** `fixtures/calls-pages.json` (its `seed` (with C3's `labelAssignments`), `pageThrough`, `cursorFrom` and
  `writeBetween` members are read by both call readers, core/ffi's `pagesCase` and
  `CoreAPICallVectorTests.PagesRequest`); the oracle against a whole-list `threadedRows`, the cursors, the pages of
  each `MessagesQuery` order and the timing in `core/store/sqlite/query_conversations_test.go`; the plans in
  `TestQueryPlansUseIndexes`. The apps (B3) read the Inbox, its split tabs, Muted and the label lists through
  `MailboxRows` (`MailRowsPage` holds a list's window and its `next`, and reads page 1 again on `stale_cursor`), and
  so do Done and the Contact pane; since #97 Sent, an account's folder and its split tabs (by message) and Starred
  (by newest) do too (`docs/plans/2026-11-21-core-api-cursors-design.md` section 7).

## Older mail (scroll past the window, phase 2)

Design: `docs/plans/2026-12-02-scroll-past-window-design.md`.

- **The cut.** A device that keeps a window of a Sync Node account's mail (the iPhone's Keep on this device) holds
  each folder whole down to an edge: the window's floor, or how far `LoadOlderMail` paged the folder since. A Direct
  account's device sync keeps each folder's newest messages (its recent limit) and holds the folder whole above the
  folder's floor (a UID); its edge is the folder's oldest held message's send date, while the floor is above 0 and
  the account doesn't download the folder's whole history. A folder-backed list (`mailbox`, `folder`, `split`,
  `sent`, `done`; decision 7) leaves out every row whose newest message was sent before the highest edge among its
  account-folders, or has no date; a returned reminder a split lists first stays. All Inboxes waits at the highest
  edge, so a whole account's old mail doesn't list above mail of another still to come. A Node's edge is compared at
  its received second: mail is received after it is sent, so mail still on the Node sorts below the cut. A Direct
  folder's edge reads only the messages above its floor (a view's page leaves some below it).
- **Views** (the design's "Device views page too"). `flagged` (Starred) and `muted` wait the same way at an edge per
  account of their own view of its mail: the account's starred mail, the mail of its muted threads (the view's key
  hashes the account's normalized roots, so muting another thread starts the view again at the window; an account
  with more than 256 roots keeps its muted mail on the device). `mailboxQuery.unreadOnly` on a folder-backed list
  makes each account-folder's edge its unread view's (the rows stay the same; the host shows the unread ones). A Sync
  Node account's view starts at the window's floor (unread: the folder's own edge) and moves with its view pages,
  only under a Node whose stored features list `mail_view_pages.v1` (under an older Node, Starred and Muted aren't
  cut, and Unread only waits at the folder's own edge and pages the whole folder). A Direct account's view has an edge in each
  windowed mailbox (unread: its folder's), at the oldest held message above the lower of the mailbox's floor and the
  view's own. `label` (labels are the device's own) and `contact` (the Contact pane never pages) are never cut.
- **`MailboxRowsResult.older`**, on a folder-backed list's last page only: `{state: available}` or `{state: failed,
  retryAfter}` (seconds since 1970: the failure plus 30 s; the read needs no clock); absent when the list is whole.
  A Node whose stored features lack `mail_mailbox_pages.v1` has no edges, so its lists end as before.
- **`LoadOlderMail{query, force?}`** (submit only, writer only; the Mac's app over XPC, admitted `app: submit`)
  answers `LoadOlderMailResult{loaded, older?, shown?}`: one page (50) of the blocking account-folder's older mail, through
  the mirror of the running Node client that serves its Node (`Mirror.PageOlder`), committed as old mail (never
  notifying, marked listed, outside the window's count); for a Direct account through the device sync engine
  (`Engine.PageOlder`: the 50 highest UIDs below the floor, `provider.SyncOlder`), committed as synced mail (never
  notifying, no rule runs) with the floor lowered below the page, so later passes keep it as the folder's own and a
  floor of 0 makes the folder whole; a split tab reads up to 3 pages while a page brings it no row. A view's step
  reads one view page from the Node (`Mirror.PageOlderView`, `POST /v1/mail/view-page`), committed the same way, or
  for a Direct mailbox the view's `UID SEARCH` below the view's floor (`Engine.PageOlderView`: `FLAGGED`, `UNSEEN`,
  or the roots as ORed `HEADER Message-ID`/`In-Reply-To`/`References`, 16 a search), committed as an older page that
  keeps the folder's floor and moves the view's (0: the view is whole there); a call on a list with views reads up to
  8 steps while a step brings it no row (under `unreadOnly`, no unread row); a step on a folder's own edge ends it.
  `shown` is answered only when the list filters its rows (`unreadOnly`) and a step paged a folder whole (a Node
  without `mail_view_pages.v1`): whether the call brought a row the filter shows. The apps hold the footer for a tap
  after a call that answers false, so such a list never downloads its folder unasked; without `shown` the list's own
  rows after the call tell (`load-older-mail-unread-only-*`; seed `viewPages: false` for an older Node). One step
  per account-folder or view at a time (a second call joins it). A failure (no client, no session, the Node
  unreachable or refusing; a Direct account's mail server unreachable or refusing) is recorded on the folder (a
  view's on the view); without `force` a call within 30 s of it answers failed at once.
- **Mode-neutral.** Neither member names a mode: the edges come from `sqlite.OlderMailEdges`' sources and the step
  from `olderMailStep`, a Sync Node or a Direct account's (decision 3).
- **State.** The Node mirror's paging record (`core_store_meta`, `node_mirror.paging.<account>`, beside the backfill
  position): the window's floor, and per folder the horizon, the Node's continuation, exhausted and the last
  failure, and the same per view (`views`: `flagged`, `unseen:<folder>`, `muted:<hash>`); bound to the account's
  binding and snapshot generation. A Direct account's: its folders' sync cursors (the floor; a complete history is
  exhausted) and `direct_sync.paging.<account>` (per folder and UIDVALIDITY, the window's floor before the first page,
  the last failure, and per view its floor, exhausted and last failure). No schema change.
- **Calls.** `fixtures/calls-pages.json` (`pages-older-*`: `seed.olderMail`, DebugSeedMailbox's `olderMail`,
  makes windowed accounts, Direct ones with `direct`, and a folder entry's `view` seeds a view's paging; a pageThrough
  projection carries the last page's `older`; `load-older-mail-*`; the views' cases are `pages-older-view-*` and
  `load-older-mail-view-*`). A step against a Node: `core/ffi`'s `submit_load_older_mail_test.go` and
  `submit_load_older_mail_view_test.go`; against an IMAP server: `submit_load_older_mail_direct_test.go` and
  `core/engine/device`'s `older_test.go`; the mirror's requests: `node-client-v1` `mirror-pass-v1` `paging-*`, and
  `core/nodeclient/mirror`'s `paging_view_test.go` for view pages.
- **Counts** (phases 4 and 6, decisions 5 and 11). A windowed list reaches all of its folder's mail, so its counts
  are the server's. `FolderUnreadCounts`: a windowed Sync Node account's folders show the Node's unread messages, a
  windowed Direct mailbox the server's `STATUS (UNSEEN)` (read for each windowed mailbox a pass synced), each moved
  by the local change since (`max(0, server + local now − local then)`); a whole account or mailbox counts what the
  device holds. `UnreadCounts{path: INBOX}` without a query: a windowed Node account's Inbox is the Node's unread
  conversations (`unreadConversations` of `node-sync.mail-unread-counts.v1`, read on
  `GET /v1/mail/unread-counts/conversations`) moved by the device's unread Inbox conversations since; a windowed
  Direct Inbox is the device's unread conversations plus the unread messages only the server holds (`UNSEEN` minus
  the folder's unread messages on the device when it was read), never below the device's own count; any other
  account, a search, and any other path count what the device holds. A Node without the conversations route leaves
  its accounts' Inbox at the device's count. `SplitCounts`' All tab without a query is that same Inbox count (the
  badge's number); the other tabs count the mail on the device, so the tabs need not add up to it. An older page's
  unread mail joins the local baselines, so paging moves no count. State: `node_mirror_unread_counts` and `node_mirror.unread_conversations.<account>` (`core_store_meta`)
  for a Node, the `direct_sync.paging.<account>` record's `unseen` for Direct; no schema change. Tests:
  `core/nodeclient/mirror`'s `unread_counts_test.go`, `core/engine/device`'s `unseen_test.go`.
- **The push badge's parts** (decision 6). `UnreadCounts{path: INBOX, byNode: true}` adds `nodes`: each Sync Node
  all of whose accounts in scope count its unread conversations, with their part of the count (lowercase Node ID).
  A Node's push badge is that same number, so the iPhone records the parts with the badge
  (`NotificationBadgeLedger`) and a push from such a Node shows the rest plus its badge. A Node with an account
  that counts otherwise (whole, in fallback, an older Node) has no part.

## Opening a conversation (client-runtime C2, #32)

Design: `docs/plans/2026-11-19-client-runtime-design.md`, section 4.2 items 3 and 4.

- **`ConversationOpen{messageID, scope, inlineBodyBytes?}`** (call or submit, any role) answers
  `ConversationOpenResult{accountID?, sourceGeneration?, thread?, anchor?, keySet?, messages, drafts}`: in one read, what the reader
  made `ThreadDetail`, `MessageAccount`, `ReadThread`, and `MessageAccount`, `MailSources` and `MessageAttachments`
  per message answer (3 + 3N calls). The messages and drafts are `ThreadDetail`'s, by its rules; each message
  (`openedMessage`) carries its attachment metadata when the owner holds it. `accountID` is the opened message's
  owner when the scope covers it, `sourceGeneration` its source's generation (0 without a row, as Swift reads it), so
  the host stamps attachment IDs without another read; `thread` is the opened (else the last) message's thread row.
- **Bodies.** A message's plain and HTML bodies each come inline when at most `inlineBodyBytes` UTF-8 bytes (default
  65536; 0 sends every non-empty body by reference); a larger one is left out (`body` empty, `bodyHTML` absent) and
  named in `bodyRefs`. The store reads its size with `octet_length` and never loads it, nor spends it from the reply
  bound. Drafts' bodies always come inline (a reply continues them). Issue 91 adds `maxBytes` and
  `inlineNewest` (section "Budgeted body reads").
- **`MessageBody{messageID, part: plain|html, destination?}`** reads one part as a summary carries it (plain falls
  back to the preview when the stored text is empty): `coreBytes` (inline up to 64 KiB, else a tmp file), or, with
  `destination`, written to a temporary file beside that path (0600) and renamed into place, answering only
  `byteCount`. A message the store doesn't have is `not_found`; a missing part answers `byteCount` 0, no bytes, no
  file.
- **`AttachmentBytes.destination`.** The range is written to the host's path the same way and the answer is
  `byteCount`; nothing goes through the core's tmp directory. It is one ranged read (SQLite loads a blob whole for
  `substr`, so the 512 KiB chunk loop the Mac and iPhone used loaded a 50 MiB attachment 100 times). A stored
  attachment is at most 50 MiB, so `length` (≤ 64 MiB) covers any part. Without `destination` it is as before.
- **Destinations** must be clean absolute paths (`invalid_request` otherwise); the host owns the directory. None of
  these reads is in the app channel's admission list: the Mac app reads them on its own reader core.
- **`DebugSeedConversation{messages, drafts}`** (debugHooks; writer only) seeds a conversation with bodies,
  attachments (payloads of `byteCount` bytes) and `\Draft` copies for the vectors.
- **Calls.** `fixtures/calls-pages.json` (`seed.conversation`, `$DATA` and the result projections its description
  names, read by `pagesCase`/`openProjection` in core/ffi and `CoreAPICallVectorTests`); the equivalence with the
  3 + 3N reads and the measurement in `Tests/PlainpostUITests/ConversationOpenTests.swift`.

## Conversation keys (conversation-state slice 5, #23)

Design: `docs/plans/2026-11-19-conversation-state-design.md`, §2.2, §2.3 and §5.1; the key is `Protocol/conversation-key-v1`.

- **`messageSummary.conversationKey`** is the message's conversation key (`cv1_`, `cv1s_` or `cvl_` and 40 hex digits;
  store schema 23's `messages.conversation_key`), a pure function of its own headers. The sync stores the key the
  device engine computed from the provider's headers as read (`store.IncomingMessage.ConversationKey`); a sent copy
  and the Node mirror key the headers they store (the mirror from the Node's headers, as the Node keys them at ingest;
  the Node's own value wins once the mail-mode delta carries it). Absent for a row no writer keyed (the DEBUG seeds).
  `RuleCandidates` leaves it out, as Swift's row has none.
- **`ConversationOpenResult.anchor` and `keySet`**: the conversation's anchor (the key of the header-rule top of its
  earliest message's parent chain) and its key set (the anchor, then its messages' distinct keys, ascending, at most
  32), which an object is filed with. Both absent when no covered account owns the conversation or the top has no
  key. Gmail thread aliases (`gmt1_`) aren't in the set yet: they hash the account's address, which the core doesn't
  hold (#30).
- **Not the list grouping.** The apps' `MailThreading.listGroupKey` (renamed from `conversationKey`) groups the lists
  by thread ID and moves with regrouping. The older members named for it (`messagesFilter.conversationKey`,
  `knowledgeRanked.activeConversationKey`, `nodeBulkHiddenRow.conversationKey`, the snooze payload's
  `conversationKey`) keep their names and that meaning for now.

## The Direct↔Node switch (phase 6, P6-sw)

- **Requests** (decision 9; writer only). `AttachNodeAccount{accountID, nodeAccountID}` (submit) is a move's switch
  to that membership's Node (#76; `node_unavailable` while its client doesn't run), in Swift's order: an unknown account fails (`notOnDevice`), one on the Node answers `moved`, the admission is checked before
  anything is recorded, then the account gets a pending switch and switches now if the Node's copy is ready (while
  a pass runs it answers `switchPending` at once); it answers `moved`, `switchPending` or `failed` with a
  `nodeSwitchProblem` (a reason and a diagnosis code; the words are the app's).
  `ReleaseNodeAccounts{nodeID?}` (submit, #76) releases one Node's accounts (every account whose source names
  `nodeID`; without it, every account of a Node no running client's verified trust names, `node_unavailable` while
  one can't be read): kept Direct when signed in here, removed with its mail when not, left alone when the sign-in
  couldn't be read. The data-loss guard across memberships: an account not signed in here that another live Node
  lists stays (`failed`, `release.served_by_live_node`), and so does one when another live Node's catalog can't be
  read (`release.live_node_unread`); another Node's accounts are never touched. The released Node's conversation
  objects: its cache and cursors go; its unsent object writes go on a team's release and stay queued for that Node
  alone on a personal one (owner decision 2026-11-21: the sender reads only its own membership's Node's writes,
  `ConversationObjectWritesFor`, so they go out only if this device joins the same Node again). `erasedNodeIDs`
  names the released Nodes whose records were erased (the hosts pass each membership that ended `erased`): their
  writes are dropped; with `nodeID` it may name only that Node (`invalid_request`). `ReleaseAllNodeAccounts` is gone. `NodeSwitchDiagnosis` (call or submit) answers the
  pending switches and the accounts the Node no longer lists. `ImportNodePendingSwitches` (submit) is the one-time
  cut-over of Swift's stored pending switches. The event `NodeAccountsChanged{accountIDs}` follows
  every change the switcher makes (`AccountsChanged` since CR-5); each source write the switcher makes logs its `sourceChanged` change (P6-e) and
  emits `MailboxChanged` at the store's last change, so the hosts' replay ends the account's Direct work at once. A new error code, `node_unavailable`: an attach while no Node client runs.
- **Accounts.** The switcher reads the core's registry (CR-5): an account is signed in here when its row names
  servers and the vault's `SecretProbe` finds its IMAP password or refresh token; not signed in here only when the
  row names no server or the probe answered `absent` (S1: `unreadable`, a failed probe or an answer it can't read
  never releases, since a release removes such an account with its mail). A catalog account gets its own row
  (origin `node`, no server unless Gmail's, password sign-in), and a Node-only account leaves through the core's
  deletion (`DeleteAccount`'s steps, the purge fenced at the Node source's generation). The one host request left is
  `NodeSwitchMoving` (whether a move is giving the Node its copy: a pass doesn't switch meanwhile), until CT-4.
- **Calls.** `fixtures/calls-switch.json`.

## The router's send paths (phase 6, P6-r2)

- **Submits** (submit only, writer only; a reader core is `forbidden`). `SendMailIntent` (`draftID`,
  `approvedContentHash`, `operationID`) journals and dispatches a send: the draft save then the send under one row, to
  the Node in node mode, Direct through the device outbox in fallback; only the approved content goes, and a send
  never started fails after an hour without the Node. It answers `MailIntentDispatch`; a draft with a send in flight
  is `already_submitted`. `JournalArchiveBatch` (`messageIDs`, `archiveMailbox`) journals one archive row per
  message in one write and answers `JournalArchiveBatchResult` (`intents[{messageID, operationID}]`);
  `DispatchArchiveBatch` (`operationIDs`) sends them, up to 100 per Node archive in node mode, and answers
  `DispatchArchiveBatchResult` (`dispatches`). `ApprovedSendRoute` (`sendRequestID`, `approvedContentHash`) routes
  an approved send the host already claimed (the Mac's approved delivery: the claim, approval policy and audit stay
  in Swift) and answers `ApprovedSendRouteResult` (`requestStatus`, `dispatch`); an unclaimed request, or an `approvedContentHash` other
  than the one the request's approval recorded, is `invalid_request`. `SubmitScheduledJobOperation` (`nodeAccountID`, `body`: the app's
  `plainpost.app.scheduled-job-operation.v1` request, base64) signs it through custody (or re-sends the bytes signed
  within the last 120 s for the same key, mailbox and variant) and submits it on the Node lane; it answers
  `ScheduledJobOperationResult` (`status`, `body`) as the broker relayed the Node's answer, and a body that isn't a
  scheduler operation is `node_failure` `pathNotAllowed`.
- **Calls.** `fixtures/calls-intents-send.json`.

## Calendar (phase 7, P7-a1)

The calendar's one request surface (phase 7 plan, decisions 3–6, 12 and 16). P7-a1 is the only batch that edits this
group's schema; the engines that answer it register later (P7-e1, the device engine; P7-n1, the Node client).

- **Shapes** (decision 3). The requests carry node-calendar-v1's native shapes, copied into `$defs` as `calendarWire*`
  (this schema has no cross-file `$ref`). `core/api/calendar_shapes_test.go` fails when a copy's types, required
  members, bounds, enums or nullability differ from node-calendar-v1's, by the rules `calendarWireIdentifier`'s
  `$comment` states: a union without a kind is the join of its branches; a member that may be null or `""` is optional
  here; a message's own `kind` const and cross-member `oneOf`/`not` constraints stay with the wire codec
  (`core/calendar/wire`). Bounds are checked from node-calendar-v1's generated constants (`core/ffi/bounds_calendar.go`).
- **Routing** (decision 4) is the core's: an account whose mail source is `node_backed` uses the Node's calendar, in
  `node` mode and in `fallback` alike; a Direct account, or one without a source row, the device engine. Every answer
  that names an account carries its `route`.
- **Calls** (decision 5; either role, never the network, uncancelled on a call): `CalendarAccess` (route and the state
  the UI shows: `ready`, `connect`, `needsCalendarAccess`, `signInAgain`, `unavailable`), `CalendarConnections`
  (1…16 accounts), `CalendarWindow` (one merged week over 1…16 accounts: events ordered by `startInstant`, `endInstant`,
  `accountID`, `calendarID`, `id`, each with its calendar's `color`, resolved instants in Unix ms and, all-day, its days;
  `hidden` calendars and, unless `showDeclined`, declined events left out; per account `stale`, `refreshedAt`,
  `coverage`; the window follows node-calendar-v1's rules, as `CalendarRefresh.window` does: `[start, end)`, at most
  31 days in an IANA `timezone`, else `invalid_request`), `CalendarEvent`, `CalendarInvitations` (≤ 200 messages), `CalendarReceipts` (≤ 200 operations) and
  the pure `ValidateCalendarDraft` (the editor's validation and wire create: `core/calendar/admission`, pinned by
  calendar-draft-v1) and `ResolveCalendarTimes` (≤ 2000 spans placed in a canonical `viewTimeZone`: instants and,
  for a date, its days, or which end is `refused`; `core/calendar.ResolveTimes`, pinned by calendar-time-v1). The
  window's instants and days come from the same rule, whatever the engine answered; an event it refuses isn't drawn.
- **Calendar file state** (R7, P7-e1's handoff). Every account's `CalendarAccessResult`, whatever its route, carries
  `store` (`calendarStoreState`) when the device calendar file has something to say, and omits it otherwise (the file
  is the device's: a device whose last Direct account went still hears it). The writer announces
  `calendarChanged{access}` for every account when the state changes (an open's carry-over, a give-up, an account
  erasure reaching a kept file; `core/ffi/calendar_store_state.go`): `carryOverPending` (a reset's carry-over hasn't copied the durable rows yet; connections may look gone until
  it does, and queued invitation mail waits), `carryOverFailedFile` (the kept `core-calendar.sqlite.failed-<ts>` whose
  copy was given up on: its connections and journal are lost to the app, the file is kept for support) and
  `unerasedAccounts` (deleted accounts whose rows, and the CalDAV passwords they name, a kept file still holds because
  it couldn't be read; retried at every open). Account erasure reaches every kept file it can read
  (`core/store/calendarsqlite/failed_files.go`).
- **Submits** (submit only, writer only): `CalendarRefresh` (with `subscribe`, every 5 minutes while the window shows),
  `CalendarConfigure` (`node`: the Node's connection command; `caldav`: a Direct CalDAV server and its own password;
  `googleExistingGrant`: Direct Google on the calendar grant the account holds; `googleGrant`: Direct Google on a new
  calendar-only sign-in's code, which the core redeems and keeps as the account's calendar grant, SPEC-H §8.1), `CalendarDisconnect`, `CalendarCommand` (create, edit,
  respond: its receipt), `CalendarFollowOperation` (an app ledger's pending create or response, decision 12),
  `CalendarIngest{accountID, messageIDs}` (P7-u3: 1…200 unique messages; answers `Accepted`). A reader may submit
  `CalendarCapabilities` (`accountID`, or `pairedNode: true` for the paired Node's).
- **Invitations on Direct mail** (P7-i1, P7-u3). `CalendarInvitations` never reaches the provider. On the writer it
  ingests the calendar leaves already stored and hands what needs the provider (a missing leaf, an old message's
  discovery) to its loop, which sends `calendarChanged{invitations}` when done. A reader core (the Mac app's) can't
  write: its answer carries `ingestPending`, the asked messages a full read would still do something for (absent when
  none, and always absent on the writer and for Node-backed accounts). The app forwards them to the writer with
  `CalendarIngest` and reads again on `calendarChanged{invitations}`. The writer ingests what is stored at once (and
  says `calendarChanged{invitations}` if that settled something), queues the rest for its loop, skips a message it no
  longer has, and queues nothing for a settled message (the discovery markers bound repeats). A message's stored
  invitations are settled while every calendar leaf of it is stored and the account's verified addresses are the ones
  it was ingested against; otherwise both cores list it for ingest again, and the re-ingest's trust and attendee
  address replace the earlier ones (an alias verified later turns `unresolved` into `actionable`). The Node keeps no
  settlement record (no such table on Postgres): it re-ingests on every read and replaces its stored rows with the
  re-ingest's. A Node-backed account's `CalendarIngest` is a no-op `Accepted`.
- **Account deletion** (P7-u3). `PurgeAccountMail` (deletion only) also erases the account's whole calendar in
  `core-calendar.sqlite`, in both groups. A Node-backed account's pending operations move to the account that stays on
  its Node. Its CalDAV passwords are deleted (`secretDelete`) in the background after the commit. The purge's answer
  never depends on the calendar: an erasure that meets a `ResetStore` swap is applied at the next attach.
  `RemoveAccount` without `deleteSecrets` leaves the calendar alone, because the registry also uses it when an account
  only stops being registered.
- **Merged answers.** A route that can't answer marks only its own accounts (`problem`; `stale` in a window or refresh).
- **Refusals.** `calendar_failed` with `error.calendarProblem` (node-calendar-v1's `category` and `code`). Until a
  route's engine registers, every routed request answers it with category `unavailable`, and `CalendarAccess` answers
  state `unavailable`.
- **Reset Mail Storage** (decision 6). `ResetStore{force?}` asks the calendar first: steps in flight get up to 15 s to
  reach a durable state; past it `ResetStore` answers `calendar_busy` (`error.calendarBusy{steps}`) and nothing changed,
  unless `force`, which carries them over as uncertain. `core-calendar.sqlite` follows `Config.resetStore` at open and a
  reader's reopen after `StoreReset`, keyed by the mail file's epoch.
- **Event.** `CalendarChanged{accountID, scope: connections|window|invitations|receipts|access, operationIDs?}`,
  coalesced per account and scope (at most one per 250 ms), replaces the polls.
- **Debug** (`debugHooks`): `DebugSeedCalendar{scenario, accounts[{accountID, route}], now, timeZone?}` (writer; P7-seed: each
  account takes its route for the core's life, a fake Node behind a Node account's route or an in-core CalDAV server
  connected through the device engine for a Direct one; `core/ffi/debug_calendar.go`) and `DebugCalendarWireCheck` (either role;
  node-calendar-v1's Swift reader through the core's codec). `DebugCalendarWireCheck{family, wire}` decodes `wire` as a
  protocol-v1.json `family` with `core/calendar/wire` (`wire.CheckFamily`, the Go reader's own path) and answers
  `{accepted, canonicalDigest?}` (the canonical bytes' SHA-256, present exactly when accepted); a family without a codec
  is `invalid_request` (P7-b1).
- **Calls.** `fixtures/calls-calendar.json`.
- **Node accounts (P7-n1).** Calls answer from the core's Node cache in `core-calendar.sqlite`, never the network: a
  window, event, connection list or invitation not fetched yet answers what is cached (an uncached window is empty and
  `stale`; an uncached event or connection list is `calendar_failed{unavailable}`) and the writer fetches it in the
  background, then sends `calendarChanged`. `CalendarAccess` reads the cache too: `ready` (an enabled, writable
  calendar), `connect` (none), `unavailable` (calendar off, or nothing read yet). `CalendarRefresh` fetches connections
  (capabilities when an hour old) and the window with `refresh`; `subscribe: true` refreshes it every 5 minutes for
  15 minutes after the last subscribe (renew it; a renewal of the same window within 30 s of its fetch doesn't fetch);
  a refresh without `subscribe`, or `lifecycle(background)`, ends it. `CalendarCommand` records the operation in a
  durable ledger before sending and follows its receipt until it settles; `CalendarReceipts` answers from the ledger:
  `receipts` (the last receipt read), `unknownOperationIDs` (the Node said never admitted, or this core never sent or
  was handed it), and neither while a sent operation's receipt isn't read yet. After a failed `CalendarCommand`, read
  `CalendarReceipts`: unknown means nothing reached the Node; neither means it may have, and `calendarChanged{receipts}`
  says when it's known. `abandonedOperationIDs` (P7-u1) is terminal: the core stopped checking (a Node operation
  followed 7 days without a settled receipt; a Direct write read back 12 times without proof). Its outcome is unknown
  for good (it may have applied), nothing sends it again, its last receipt (if any) stays in `receipts`, and
  `calendarChanged{receipts}` names it once when it is given up. `CalendarConfigure` takes the `node` command only.

## Source fences (phase 6, P6-e)

- **Writes decided under a source** (phase 6 plan, decision 7). `SaveDraft` and `RecordRuleActions` take
  `expectedSourceGeneration` (the draft's or the request's account); `SetMessageLabel` and `MailLabelWrite` take
  `expectedSource {accountID, generation}`. The host reads `MailSources` and checks the source's kind first
  (`CoreSourceFence`); the core checks the generation again in the write's own transaction and refuses a write whose
  account has no source row or another generation: `store_refused` with `storeRefusal` `generationConflict`, nothing
  written (Swift: `NodeMailModeStoreError.generationConflict`). Every source write moves the generation by one (or
  creates the row at 1), so the generation alone says the source the host checked is still the account's. Without
  the members a write is unfenced, as before.
- **`sourceChanged`.** Every account source write (`CreateNodeBackedAccount`, `ReplaceMailSource`,
  `ReleaseNodeBackedAccountToDirect`, `CacheAccountSetup`'s first Direct row) logs a `sourceChanged` change in its
  transaction, after its `accounts` change: `ids` is the account, and `ChangesSince` answers its flip as the
  change's `source` (`coreSourceChange`: `account`, `from` (absent: no row before), `to` (`direct`, `node` or
  `fallback`), the new `generation`, `endDirectWork`). The Swift replay cancels the account's Direct work recorded
  under an older generation when `endDirectWork`, and reloads the accounts; it deletes nothing.
- **Calls.** `fixtures/calls-fences.json` (on an empty store every fenced write is refused; the bounds). The flips
  and their interleavings are pinned by `core/store/sqlite`'s `TestFencedWritesAreCheckedInTheirTransaction` and
  `TestEverySourceWriteLogsItsFlip`, `core/ffi`'s `TestSourceFlipThroughTheABI`, and the Swift
  `CoreSourceFenceTests`.

## Local jobs (phase 6, P6-j)

- **The runner** (phase 6 plan, decisions 10 and 13; `core/engine/jobs`). A writer core runs the device's own jobs
  from `core_jobs` (schema 13) on its wake loops (`core/engine/wake`): from Open (the Mac service: always), stopped
  by `pp_core_lifecycle(suspending|terminating)`, started again by `foreground`, and for each `RunFor` window (an
  iPhone BGTask, a push wake), which runs the jobs alongside its sync (a concurrent participant) and returns once
  the jobs due by its deadline ran. A job whose due time passed while
  the device was off runs at the next window, however late (no cap). Its decisions are the Sync Node's pure policy
  (`core/policy/schedule`, `core/policy/snooze`), read against scheduled-mail-v1 and snooze-v1 in `core/engine/jobs`.
- **`ScheduleJob{jobID, jobKind, accountID, dueAt, expectedSourceGeneration?, undoSend?}`** (call or submit; writer).
  Idempotent by `jobID`: the same schedule again answers the stored job (`created` false) whatever its state; another
  job under the ID is `invalid_request`. `dueAt` is Unix seconds (0 to the end of 9999). `undoSend`: a Direct account's Undo Send, due at the end of its
  window, with the source generation captured when the send started (required) and the draft at the content hash
  being sent. A new job is refused when the draft isn't stored at that hash for the account (`not_found`,
  `draft_conflict`, `wrong_account`), when `dueAt` isn't after now (`mail_refused`: "That time has passed. Pick
  another."), and when the account's source isn't at the generation (`store_refused` `generationConflict`, checked in
  the write's transaction).
- **The due time.** One transaction claims the job, compares the account's source generation with the job's and
  reserves the `(draft, hash)` direct send intent with it; the outbox then sends as `SendDraft` does, with the job's
  generation, not cancelled by a suspend or a window's end once claimed. The intent's states make a crash after the claim send at most once: a reserved intent is sent by the
  next claim, a submitting or uncertain one never again (`sendUncertain`), a sent one finishes the job. A moved
  generation fails the job (`sourceChanged`) and keeps the draft. A send that failed before reaching the server waits
  (a minute, doubling, at most an hour) and is retried, five attempts in all (`sendFailed`); a refusal fails it at once
  (`refused`).
- **`CancelJob{jobID}`** (call or submit; writer) deletes a job no claim has taken yet: `cancelled`, or else the job's
  `state` (absent: no such job). **`Jobs{accountID?, states?, limit?}`** (call or submit; reader or writer) lists them
  by due time; a done or failed job stays readable for 7 days.
- **Events.** `JobLate{jobID, jobKind, accountID, dueAt, beganAt, lateSeconds}` when a job began more than 2 minutes
  after its due time (an Undo Send's late send is reported, never dropped; scheduled-mail-v1's sent-push);
  `JobFailed{jobID, jobKind, accountID, failure, message?}`.
- **`SendDraft.expectedSourceGeneration`.** With it, the intent's reservation and its move to submitting require the
  account's source row at that generation and Direct, with no implicit (no row) or Node-fallback allowance; else
  `store_refused` `generationConflict`, nothing submitted, the draft kept.
- **Direct reminders (P6-d1g; plan decision 19).** `ScheduleJob` with `jobKind` `directSnooze` (mode standard) or
  `directRemind` (`if_no_reply` or `regardless`) and `snooze{messageID, subject, sender, mode?, conversationKey?,
  ownAddresses?}` is a Direct account's snooze or Remind Me on this device: the job keeps the snooze_return payload's
  canonical bytes (snooze-v1 payload-v1), and the conversation of `messageID` (else of `conversationKey`) in the
  account leaves every Inbox list on this device (lists, counts, unread, splits; not other folders) until the job
  ends (`core_direct_snoozes`, schema 14). A message the store doesn't have is `not_found`, over 500 messages
  `mail_refused`. It ends at its time (back to the Inbox, a `reminder_return.v1` return recorded as a Node's: the
  `definitionsChanged` `reminderReturns` change), when a reply wakes it (standard, `if_no_reply`: snooze-v1's
  reply-wake rule; no record), on `CancelJob` (no record), or at a Direct→Node switch (handed to the Node, or
  returned now with its reminder): snooze-v1's `local-end` cases. Each start and end logs `mailboxChanged` (the
  messages) and `directSnoozesChanged` (the job) and emits `MailboxChanged` (mailbox `INBOX`).
  **`JobDue{jobID, jobKind, accountID, dueAt, endedAt, end, notify, recorded, messageID, subject, sender}`** reports
  each end: `notify` says the reminder alerts now, otherwise the host removes the local notification it scheduled
  under the `jobID`. **`SnoozedMessages{accountID?}`** (call or submit; reader or writer) lists the live local snoozes
  with the messages they hold. A snooze pulled back from a Node binds once its mail is stored.
- **Approval decisions (core-account-registry CR-4).** `ScheduleJob` with `jobKind` `approvedDelivery`
  (`approvedDelivery{requestID, actorID, idempotencyKey?, sentMailbox?}`) or `denySend` (`denySend{requestID,
  actorID}`) is a send request's approval decision, which Swift's `approved-delivery` and `deny-send` durable jobs
  were. The approver's permission stays the host's (ApprovalPolicy). `dueAt` is the decision's time: it runs at once,
  a past one is never refused, and it is never reported late. A request the store doesn't have is `not_found`, one
  another account owns `wrong_account`. A Direct account's delivery is `DeliverApprovedSend` (its outbox row carries
  the job ID, so a resumed job reads its own outcome and never sends twice); a Sync Node account's is claimed for a
  fresh operation and routed as `ApprovedSendRoute` is. It runs once: may-have-sent is `JobFailed` `sendUncertain`
  (kept past the trim), any other failure leaves the request failed. **`JobDone{jobID, jobKind, accountID,
  finishedAt}`** reports a decision that finished without failing. The account's unfinished decisions and its
  uncertain deliveries hold a mail source switch (`operationUnresolved`, read in the switch's transaction; Swift's
  own wrapper still passes its durable jobs until CR-6) and a new request for the draft.
- **Calls.** `fixtures/calls-jobs.json` (on a fresh core: refusals, roles, bounds). The runner is pinned on a fake
  clock by `core/engine/jobs`' tests (due, late by hours, cancelled, a generation mismatch, crashes between the claim
  and the send, retries), the store's half by `core/store/sqlite`'s `jobs_test.go`, the fence by `core/engine/device`'s
  `TestSendDraftWithAStaleExpectedGenerationIsRefused`, and the whole path (suspend, a late `RunFor` window, `JobLate`,
  `JobFailed`) by `core/ffi`'s `TestUndoSendJobThroughTheABI`.

## Routed scheduling and feature availability (CR-7, #30)

The core decides which mode runs a time feature (core-account-registry design §3 and §3.1), so no shell branches on
the account's mode or encodes a job payload.

- **`Config.deviceJobs`** (`sendLater`, `followUp`; forward-compatible, an unknown kind ignored; absent `[]`): the jobs
  this host process keeps alive past its UI. The Mac's cores pass both, the iPhone none (CR-12 sets them). It feeds the
  job runner's `directSendLater` and `directFollowUp` kinds (CR-11), the switcher's hand-off of them, and the routing
  table.
- **`ScheduleMail{accountID, scheduleKind, jobID, dueAt, target}`** (submit; writer; app admission) with
  `scheduleKind` `snooze`, `remind`, `sendLater` or `followUp` and exactly the target member of its kind
  (`snooze`: snoozeJob; `send`: the draft, a Node job's display and pin, a device job's `expectedHash`; `followUp`).
  The routing table (`core/nodeclient/router` `ScheduleRoute`, over `core/policy/features` `Resolve`): a Direct
  account's snooze and Remind Me are device jobs on every platform; its Send Later and follow-ups are device jobs where
  `deviceJobs` lists them, else outcome `needsSync`; a Node account in node mode gets a signed `schedule_job` on its
  lane (`snooze_return`, `scheduled_send`, `follow_up`; the payload built by the core), `nodeLacksFeature` when its read
  capabilities don't list the feature, `nodeUnreachable` without a reachable client; in fallback `nodeUnreachable`.
  A device job is fenced by the account's stored source generation. The Node operation's idempotency key is derived
  from the operation and how often the router saw it answered (`wire.ScheduledJobKey`, Swift's
  `BrokeredNodeSchedulingClient` derivation), so a retry after a lost answer is the same request.
- **`UpdateScheduledMail{…, dueAt?, target?}`** (a device job: its time only, while unclaimed, with the runner's checks;
  a Node job: `update_scheduled_job`), **`CancelScheduledMail`** (a device job: `CancelJob`'s; a Node job:
  `cancel_scheduled_job`) and **`ScheduledMail{accountID, scheduleKind}`** (the device's jobs of the kind, or the Node's
  `/v1/scheduled-jobs/read`, each target read back from its payload). All answer `ScheduleMailResult` /
  `ScheduledMailResult` with an `outcome` (`applied`, `needsSync`, `nodeUnreachable`, `nodeLacksFeature`, `rejected`,
  `refused` with its copy, and the hosted Node's `sendingLimitReached`, `hostedPaused`, `hostedSuspended`) and the
  `route` taken.
- **`FeatureAvailability{accountIDs, features, membership?}`** (call or submit; reader or writer): `Resolve` for each
  account and feature over its source, its Node's last read capabilities (kept in the store from the mirror's
  capability reads, so the Mac app's reader answers the same; absent: `connecting`) and `deviceJobs`; `membership`
  absent is `member` when any account is Node-backed.
- **Jobs.** `coreJobKind` gains `directSendLater` and `directFollowUp`, `ScheduleJob` and `CoreJob` a `followUp`
  payload, `coreJobFailure` `missed` and `notHandedOff`, `coreJobDueEnd` `dismissed` (CR-11's kinds, now on the wire).
- **Vectors.** node-client-v1 `router-v1`'s `schedule-…` cases (the table, the key across a retry), scheduled-mail-v1
  and snooze-v1 `target-v1` (targets → payload bytes and job kinds), `fixtures/calls-scheduling.json` (the ABI on a
  fresh core; the `deviceJobs` cases pending on Swift until CR-12), and `core/ffi`'s
  `TestRoutedSendLaterOnTheMacThroughTheABI`.

## Mail rule routing and the new-mail rule pass (CR-9, #30)

The core decides where each account's mail rules run (core-account-registry design §3), so no shell branches on the
account's mode for rules. One table, `core/policy/rules` `Route` over FeatureAvailability's inputs (Protocol/mail-rules-v1
`routing-v1`): a Direct account's rules run on the device; a Node account whose Node lists `rules.v1` gets them from
its Node, in fallback too (spec D8: the device that syncs a fallback account itself records nothing, so they never run
twice); an older Node (capabilities read, no `rules.v1`) leaves a fallback account's new mail to the device and its
existing mail to nobody (`nodeLacksFeature`); capabilities not read are `none` (`connecting`); an unreadable source
`none` (`checkFailed`).

- **The new-mail pass.** Each sync page reads the account's enabled rules (`SyncRules`: scoped, with the labels this
  device has that fit the rule's scope) and evaluates every new Inbox message (`rules.NewMailEffects`, mail-rules-v1
  `new-mail-v1`): a device-routed account records the actions and labels as before; any other records nothing. The
  alert is silenced the same on every route (`NewMail.suppressed`), so moving the pass changed no notification, and
  the Mac's awaiting-rules alerts read the same rules (`MailRuleNotificationPolicy`).
- **`MailRuleRoutes{accountIDs, pass}`** (call or submit; reader or writer): `pass` `newMail` or `existingMail`; one
  `{accountID, route, reason?, nodeID?}` per account in request order, `route` `device`, `node` or `none` (forward-
  compatible), `reason` (a `featureReason`) exactly for `none`.
- **`PreviewRuleOnExisting{rule, nodeAccounts}`** (call or submit; reader or writer): MailRuleProcessor.previewExisting
  in the core. The live candidates of the rule's scope, each account routed for `existingMail`: a device account's
  matches keep what is still to do (Skip Inbox and Move to Junk only for Inbox mail no rule already moved, Move to Junk
  only with one Junk folder, Mark as Read only for unread mail, never Suppress Notification), with the rule's labels; a
  node account counts only with `nodeAccounts` (Block's existing mail), without labels, its Junk folder the Node's; a
  `none` account is left out. Answers `matches`, `counts` per account and `nodeAccountIDs`.
- **`MailRuleRoutesResult.location`** (#82): the requested accounts' answer taken together (`rules.Locate`,
  mail-rules-v1 `location-v1`): `device`, `node`, `nodeAndDevice`, or `none` with the most definite reason
  (`nodeLacksFeature` before `checkFailed` before `connecting`), so a Node whose capabilities weren't read yet reads as
  connecting, never as needing an update.

- **Removed:** `SetMailRules`.
- **Vectors.** mail-rules-v1 `routing-v1` and `new-mail-v1` (Go `core/policy/rules`; Swift pending: it asks the core),
  `fixtures/calls-rules.json` (the ABI; Go and Swift), and `core/engine/device`'s `rules_route_test.go` (the pass on a
  fallback account, an older Node, the preview's routes).

Apply to Existing in the core (#82; core-account-registry design CR-9, CR-10; mail-rules-v1 `apply-v1`):

- **`ApplyRuleToExisting{rule, nodeAccounts, availableAt?}`** (call or submit; writer only): the rule as the host
  shows it must be the stored one (else `refusal: ruleChanged`). The core previews it (as `PreviewRuleOnExisting`) and
  writes one run (`core_mail_rule_runs`, schema 32) with its items in one transaction. Device-routed matches run here in
  batches of 100, each item one savepoint: fenced on the Direct source generation it was decided under, then
  `RecordRuleActions`' held actions (jobs deferred to `availableAt`) and the rule's labels. Node-routed matches (with
  `nodeAccounts`) are the run's `node` items and one `mail_rule_apply.v1` request (`{kind, runID, ruleID,
  requestedAt}`, record ID = run ID) in `core_user_record_outbox` for that account's Node, held until `availableAt`
  (the outbox's new `available_at`). Two Nodes: `refusal: differentNodes`; an unnamed Node: `nodeUnnamed`. Idempotent
  per rule revision (the stored record's digest) and `nodeAccounts` while the run isn't cancelled (`existing: true`).
  Resumable: the writer's open finishes a run with items left. Answers `MailRuleRunResult{run, existing, skipped,
  refusal?}`; `skipped` are the scope's accounts routed `none`, with the reason.
- **`CancelRuleRun{runID, now?}`** (writer): Undo, as `cancelMailRuleRun` did; a held request is withdrawn
  (`restored`), one that may have left gets its delete sent at once (`mayHaveMoved` / `alreadyMoved` by Inbox
  membership); device items whose jobs are all still held are restored. `not_found` for an unknown run.
- **`MailRuleRunStatus{runID}`** (reader or writer): `mailRuleRun(id:)`'s counts.
- **`ImportMailRuleRuns{runs}`** (writer, once): CR-10's hand-over of the app DB's `mail_rule_runs` and the requests
  still waiting in `mail_rule_sync_pending`, before the app DB drops those tables; also drops an older build's host
  registration of `mail_rule_apply.v1`.
- **`mail_rule_apply.v1` is a core user-record kind**: pushed only (a pulled record is ignored), never uploaded at
  first, active exactly when `mail_rule.v1` is, and a released Node's requests go with it. The Node's acknowledgement
  shows the run's Junk moves at once (`ShowNodeMailRuleRun`, with each account's Junk folder as the core's roles read
  it), as the host's `acknowledgeMailRuleSyncChanges` did.
- **Vectors (#82).** mail-rules-v1 `location-v1` (Go `core/policy/rules`) and `apply-v1` (Go `core/engine/device`, over a
  seeded core store), `fixtures/calls-rules.json`'s #82 cases. Swift reads them all (`MailRuleRoutingVectorTests`,
  `CoreAPICallVectorTests`) except apply-v1's engine-only cases (a crash part way, the Node taking the request).

## The Node clients' lifecycle (phase 6, P6-h0; #76)

- **Requests** (decisions 1, 4 and 18; writer only: a reader core is `forbidden` for every one).
  `NodeClientStart{configs}` (submit) names every live membership; the writer core runs one Node client per config,
  keyed by `nodeAccountID` (none twice, nor a `nodeID`): each has the lane of its Node account's Node, its own
  reachability supervisor (`policy`: `production` on the Mac, `device` on the iPhone) over the accounts whose source
  names `nodeID` (its own `node_client_status` row), its own mirror loop and its side of the switcher; the router's
  sessions route each account's change to its Node's client, and the user records sync with the first config's
  client only. A config running unchanged is left alone, a changed one restarts its client, and a client the list no
  longer names stops and is forgotten (`started` and `stopped` name them). Each config is the shell's differences:
  `membership`, `foregroundOnly` (the iPhone), `mirrorWindow` (the iPhone's recent-mail limit unless complete history
  is on) and `approvedDelivery` (the Mac). Restart recovery is never re-run by a start: it runs once per core
  process, before the router's first dispatch (router-v1).
  `NodeClientStop` (submit) stops every client (`stopped` false when none was held); the lanes stay, and the configs
  are kept for a stopped foreground-only client's `RunFor` window and `NodeMirrorPassBefore`.
  `NodeClientSetVaultOpen{vaultOpen, lockdown}` (call or submit) is mayDispatch, for every client. `NodeMirrorWake{urgent}`
  (call or submit) wakes every running loop (`running` false, and nothing done, while none runs).
  `NodeMirrorPassBefore{deadline, nodeAccountID?}` (submit) is a push wake's pass on that client, or on every client
  when absent: the running loop's next pass, or one pass of a stopped client's own (`passed` only when every one
  passed). `NodeMirrorPasses{nodeAccountID?}` (call or submit) is that client's loop's passes, or every running
  loop's together (`running`, `inFlight`, `finished` summed, `lastSucceededAt` the latest).
- **Events.** `NodeClientState{nodeAccountID, nodeID, running, status, mirrorUnreachable}` on each client's start and
  stop and each change of its supervisor's status or its mirror's unreachable signal. After a pass that committed or removed mail, first
  `MailboxChanged{accountID, seq}` for each account in the pass, at the change log's last seq (the pass's pages logged
  their `mailboxChanged` entries; the hosts replay the log on this event, so an open list follows a message the Node
  moved), then `NodeMirrorCommitted{nodeID, accountIDs}` (the hosts' post-sync work). The mirror's new-mail alerts come from the `mirroredNewMail`
  change, which the hosts' change replay queues as a Direct sync's `newMail`. `NodeTrustSignal{nodeID, reason,
  commitDigest?, epoch?, revision?}` (P6-h2 review) for a lane answer that says this device's trust may have moved (an
  application 401, a 403 device-removed, a delta page's `trustHeadChanged`, a status trust head the host compares with
  its own; none for the `/v1/trust/…` routes): the host's trust monitor syncs the chain on it, as the Swift session's
  response observer did.
- **The client stops** at `NodeClientStop`, at the lifecycle's suspend (it starts again at foreground while the host
  holds it), around `ResetStore` and `CarryOverHeld` (it starts again on the new store) and at Close.
- **The Mac app** sends only `NodeProxyRequest` and `NodeAttachmentFetch` (submit) and `NodeMirrorWake` and
  `NodeMirrorPasses` (call) to its service (`PlainpostCoreRequestPolicy`); the service stamps every `NodeProxyRequest`
  caller `app`, so the caller is the channel's, never the payload's. The lifecycle is the service's own.
- **Calls.** `fixtures/calls-node-client.json` (on a fresh core: roles, call or submit, bounds, the answers with no
  client running). A start against a Node, its loops, a pass, the events, the lifecycle and a store reset run in
  `core/ffi`'s `submit_node_client_test.go` over `nodetest`.

## Actor and activity (team-foundations TF-14, #24)

Design: `docs/plans/2026-11-19-team-foundations-design.md` §2.7 and the "Actor shape" note in §7; the code is
`Services/PlainpostGo/core/ffi/activity.go` (kinds, actors, entries) and `core/store/sqlite/activity.go` (the log).

- **The actor** is `actionActor` `{origin: human | agent | rule, runID?, surface?}`. A request that changes mail state
  (a *mutation kind*, `mutationKinds`) is attributed before it runs; every other submit kind is listed in
  `notMutationKinds` with why it isn't one, and reads never are (`TestEveryRequestKindIsClassifiedForTheActor`).
- **Where it comes from**, in order (`mutationActor`):

  | Kinds | Actor |
  |---|---|
  | `PerformAction`, `Undo` | the request's own `actor` (the envelope's is ignored) |
  | `AnswerActionApproval` | the person who answered (`answeredBy`); an approved change's run is its proposer's |
  | `RecordRuleActions`, `MailRuleRunWrite`, `MarkAutoDone`, `SetClassification(s)`, `SetAILabels` | a rule's (`rule` on `rule`), whatever the envelope says |
  | every other mutation kind | `requestEnvelope.actor`, else `Config.channelActor`, else `invalid_request` |

  The channels: the iPhone app's core and the Mac service's open with the person (`human` on `ui`); the Mac service's
  core channel (`PlainpostCoreRequestPolicy.forwardedEnvelope`) keeps an actor the app may name (its person on `ui` or
  `shortcut`, Ask Mail as `agent` on `agent_chat` with its run, `rule` on `rule`), refuses any other, and stamps the
  CLI as `human` on `cli`, except an MCP client's signed `PerformAction`, which is `agent` on `mcp` (the actor its
  signature covers), and stamps the browser extension's native host as `agent` on `local_api` (its one admission, a signed
  `PerformAction`, whose grant is its run in the log). In Swift a task names its actor
  with `CoreRequestActor.current` (Ask Mail's turn, Auto Done) and `RequestEnvelope.attributed` carries it.
- **Rules.** A mutation's actor must be one activity.v1 records: a known origin, an agent with its `runID`, a person
  without one, a well-formed surface (an unknown one is kept); otherwise `invalid_request`, and nothing runs. A signed
  `PerformAction`'s agent carries the grant it names (`grantID`, checked by `core/actions`), and the grant is its run
  in the log and on the Node route; an outside agent with neither is left to the policy (`grant_required`).
  `PerformAction` and `Undo` with an origin this core doesn't know stay the policy's (`denied`, `unknown_origin`).
- **Journaled as it.** The actor rides the request's context (`router.WithActor`), so every row the router journals
  (a Node change is signed as it: `journaledActor`) carries it, also an archive batch's. An approved held change (`AnswerActionApproval`, #71) runs as its proposer:
  its rows carry the agent's actor (its run or grant), never the approving person's.
- **The log.** After a mutation answers, the core appends one `core_activity` row per target (schema 30, durable,
  carried over a bump; append-only; 400 days, pruned at each append; erased with its account). Action names are the
  action contract's (`mail.archive`, `mail.trash`, `mail.erase`, `mail.label_add`, …) plus `mail.undo` (with `undoOf`,
  the undone change's operation), `mail.snooze`/`mail.remind`, `draft.create`/`update`/`save`/`sync`/`delete`/`send`,
  `send.request`/`approve`/`deny`/`cancel`/`deliver`, `label.save`/`delete`/`merge`, `job.schedule`/`update`/`cancel`, `approval.approve`/`deny`.
  The approval queue: a person's answer is one `approval.approve` or `approval.deny` entry per targeted account (target
  kind `approval`, the approval ID; a re-decision that refused the run is `approval.approve` rejected), as the person's,
  and an approval that ran writes the run's per-message entries as the proposer's (the agent's), the entries its
  `PerformAction` would have written; a repeated answer and an expired approval write nothing. Routed scheduling
  (`ScheduleMail`, `UpdateScheduledMail`, `CancelScheduledMail`, CR-7) writes one entry whichever route it took: a
  snooze or Remind Me on its message, otherwise the job on target kind `job` (device) or `scheduled_job` (Node,
  operation ID the idempotency key); an answer that changed nothing anywhere (`needsSync`, `nodeUnreachable`,
  `nodeLacksFeature`, the hosted limits) none; `ScheduledMail` is a read.
  The result is how the request answered: applied (also a change journaled to leave later), rejected (a provider's
  or the mail's refusal, a failed target, a policy denial of `PerformAction`), uncertain (a send whose delivery isn't
  known). A request that changed nothing (malformed, not found) writes nothing; a retried operation writes nothing
  twice; a draft's saves by one actor within 10 minutes are one entry. The Smart Inbox's writes, Auto Done's
  bookkeeping and a rule run's items are attributed but not logged (`unloggedMutations`).
- **`ActivityLog`** (a read, any role) pages it newest first by `accountID` and `threadID`; each entry is activity.v1
  (the Node's shape, `TestActivityEntryIsTheNodesShape`), principal `device` with this core's device ID.
- **Calls.** `fixtures/calls-activity.json` (the actor's sources and refusals, reads ignoring it, ActivityLog's
  bounds); every kind's actor and entries in `core/ffi`'s `TestMutationKindsRecordTheirActor`, real requests Direct
  and Node in `TestActivityOfRealRequests` and `TestActivityOfADirectChangeAndItsUndo`, the log's store rules
  (carry-over, retention, append-only, purge) in `core/store/sqlite`'s `activity_test.go`.

## The account bootstrap manifest (#87)

The core keeps the account bootstrap manifest the apps verify Central link documents with
(`docs/plans/2026-11-22-backup-root-design.md` §6). It is built with the production trust
(`core/bootstrapkeys`: copies of `Protocol/account-v1/fixtures/production-root-set.json` and
`central-bootstrap-manifest-v1.json`, kept equal by a test).

- **`Config.centralOrigin`** (optional): the app's Central, a canonical https origin (lowercase host, no path, no
  `:443`); another form fails the open (-1, `fixtures/open.json`). A **writer** given one fetches
  `<centralOrigin>/.well-known/plainpost/account-bootstrap-keys` at start when due, then daily with jitter, and keeps a
  newer response, verified under the pinned roots, in the store's carried meta (`client.carried.bootstrap-manifest.v1`,
  which a schema bump or a reset carries over). A reader never fetches.
- **`BootstrapManifestStatus`** (call or submit, reader or writer): the held response (`response`, bundled or
  central), its current manifest's version and window (Unix seconds), `valid`, `needsUpdate` (the last 30 days, or
  expired), the last authenticated check (`checkedAt`) and why attempts since failed (`lastFailure`). The rules are
  `Protocol/account-v1/fixtures/manifest-refresh-v1.json`; the ABI tests are `core/ffi`'s
  `bootstrap_manifest_test.go` (no call fixture: its answer depends on the wall clock against the production
  manifest's window).
