# Provider conformance fixtures

These version-1, language-neutral fixtures cover Gmail, iCloud, and generic
secure IMAP/SMTP behavior. They deliberately separate two kinds of evidence:

- `cases[].script` is an ordered byte transcript for a local peer. It proves
  client wire behavior and remains the only source of raw peer bytes.
- `operations[]` is a strict, typed semantic stimulus plus a full expected
  result union. Its input configures the semantic peer and named public
  operation; its expected result is compared only after actual client/cache/
  server output is observed. It is joined to a case by ID, never decoded from
  a final client command.

`imap-transcripts.json` has 23 typed operations for mailbox discovery, `sync`,
wait, mutations (including `set_flags` add/remove/expected-mod-sequence and
Gmail-only `set_labels` deltas), lazy part fetch, TLS, OAuth, and Sent
behavior.
`smtp-transcripts.json` has 20 typed submit operations. Each has a canonical
envelope, RFC 5322 source and Message-ID, explicit peer capability set, phase
scenario, Sent behavior, cancellation phase, and an exact outcome or
provider-error expectation.

Every driver must reject unknown nested fields, require a one-to-one operation
and case ID set, enforce bounded/canonical values, validate the
provider/authentication/Sent binding, and compare the complete action result
for exact equality. An expected-only mutation and a peer-output mutation with
unchanged expected data must fail. A mutation of a raw transcript's final
client command must not alter the typed operation executed by the semantic
runner; separate raw-peer tests must reject that mutation.

IMAP input is a closed action-discriminated union rather than a shared
placeholder bag. Its full result union contains the frozen public outcome
states/codes and Sent-copy states; non-submit operations require
`not_applicable`. In particular, a Gmail Sent-copy `append` is the typed IMAP
no-op result (`applied`/`applied`/`not_applicable`), a reconciliation cursor
may validly have `scanUID < lastUID`, and the named oversized catalog/labels
case independently drives an oversized catalog response line and a real
Gmail labels literal.

A semantic page's `nextCursor` projects the opaque cursor: `lastUID` is the
highest UID read and `scanUID` how far the sweep in progress has got. A first
sync (`baseline`) reads upward from UID 1, so its two are equal. After it, a
sync reads only what changed: new mail newest first (so `scanUID` is the
lowest UID of the run read so far, below `lastUID` while older new mail is
still to come), flags and labels without bodies, and never a message it
already holds. `generic-incremental-cursor-page` pins that: its peer holds
UIDs 1 to 3 and its cursor has read UID 1, so the one-message page is UID 3,
with `lastUID` and `scanUID` 3 and more to come. Until 2026-10 it pinned the
old behaviour, which read UID 1 again (every steady-state sync re-read the
whole mailbox, headers and bodies). The Go and Swift drivers both answer it
from a peer whose newest message is UID 3.

The MIME corpus has 31 literal RFC 5322 sources plus seven generated cases
containing eight N/N+1 dimensions. Every generated case has one closed,
deterministic `generator`; both language drivers must send every generated
boundary through their real sync and lazy-hydration path, not a metadata-only
fixture projection. The shared sources cover RFC 2231 continuations and
decomposed Unicode normalized to NFC, as well as duplicate/malformed
Message-ID and address count/aggregate bounds. The named
`attachments-256-and-metadata-64kib-boundaries` case has one
`repeated_parts` generator with the closed `attachment_boundaries` payload.
That single payload carries attachment count 256/257 and canonical attachment
metadata 65,536/65,537 bytes (path, filename, MIME type, disposition, and
Content-ID UTF-8 bytes), so its two fixed sub-boundaries still exercise all
four N/N+1 values without a plural generator collection.
The 50 MiB per-part generator emits base64 wire input so Go and Swift prove the
decoded-byte boundary through their real paths; Go separately bounds wire
literals while decoded bytes remain the authoritative limit. Go's
message-wide attachment budget is likewise metered after transfer decoding,
and aggregate overflow closes/releases the underlying part transport without
requiring caller `Close`.

The decoded view (`expected.normalized`) is what the apps' decoder (Swift
`MIMEMessageDecoder.providerProjection` and `decodedAttachments`) and the
Node's (Go `NormalizeMIMEMessage`, `DecodeMIMEAttachments`,
`DecodeCalendarParts`) must agree on, since spec A phase 4 swaps the first
for the second:

- headers: the RFC 2047-decoded subject and address display names (raw 8-bit
  header bytes are UTF-8), canonical Message-IDs;
- `textBody` / `htmlBody`: the display bodies, charset-decoded to UTF-8 and
  NFC, line breaks as on the wire (CRLF). A body whose bytes aren't its
  declared charset falls back instead of failing: undeclared or US-ASCII text
  is read as ISO-8859-1, UTF-8 or an unknown charset as Windows-1252;
- `parts`: every attachment leaf in path order with its filename (RFC 2231 in
  any charset, RFC 2047 encoded words, NFC, sanitized), media type,
  disposition, Content-ID as the header gives it (trimmed, not held to
  Message-ID syntax: `<logo>` and `logo` are kept so `cid:` images resolve)
  and transfer-decoded bytes, never charset-converted;
- `calendarParts`: every text/calendar leaf (attachment or not) with its path
  and upper-cased `method`.

A multipart cut off before its closing delimiter keeps its parts, the last one
running to the end of the message
(`missing-closing-boundary-keeps-parts`).

`pending` (optional, as in Protocol/README.md) names a side that doesn't meet
a case yet; only that side skips it. No MIME case is pending now.

A message/rfc822 part with no attachment or inline disposition, filename or
Content-ID is an inline forward (`bare-message-rfc822-shows-inline`): its text
joins the outer body and its attachments are the message's, numbered as IMAP
numbers an encapsulated message (the Node fetches them by that path); its
calendar parts are not the message's own. A text/* attachment keeps its bytes
as sent (`text-attachment-keeps-charset-bytes`).

Execution boundaries are intentional:

- Go executes IMAP operations through `ProviderSession` and SMTP operations
  through `liveRuntime.submit`, including fixed Gmail/iCloud profiles and the
  reject → refresh → persist-before-retry Gmail OAuth path.
- Swift executes the public IMAP and password StartTLS surfaces against local
  semantic peers. Swift has no public Gmail OAuth-submit, iCloud Sent-policy,
  or context-cancellation API, so those shared typed fields are checked by
  explicit test-only contract boundaries. They are not represented as invented
  Swift production APIs.

Provider workarounds the apps learned first (Spec E, E2 "provider fixtures"),
pinned so the shared core inherits them:

- No SMTPUTF8 (Purelymail): a client refuses only a message that needs UTF-8
  (a non-ASCII envelope address or raw header byte) when the server doesn't
  offer SMTPUTF8 (`smtputf8-required-but-missing-rejects-before-data`). An
  ASCII message, such as an RFC 2047-encoded subject, gets a plain MAIL FROM
  and is accepted (`purelymail-no-smtputf8-ascii-encoded-subject-accepted`).
  Both semantic peers follow that rule; before 2026-11-07 they expected QUIT
  whenever SMTPUTF8 was missing.
- The first header field (the iOS fix of 2026-10-08): both semantic IMAP peers
  serve the synced message with From as its first header field, so every sync
  case reads a header literal whose first field is the sender;
  `generic-header-literal-first-field-is-the-sender` names it (a one-message
  baseline page whose sender comes only from that first field).
- A stray EXPUNGE (another client's) inside a flags read doesn't fail it: UIDs
  don't move, so every row the answer holds still counts
  (`stray-expunge-during-flag-read-keeps-the-page`: the peer's
  `metadataBehavior` `stray_expunge` ends every FETCH answer with
  `* 3 EXPUNGE`, and the page is the plain one). The apps' sequence-number
  flags read of a large mailbox still refuses an EXPUNGE, since its sequence
  numbers would shift; the core reads flags by UID only.
- A folded DKIM `h=Date:From:…` continuation is no Date field
  (`folded-dkim-h-date-is-not-the-date` in the MIME corpus; the apps' header
  parser took it for one in 2026-10 and the mail sorted below everything). The
  corpus's `date` is the Date header's time in RFC 3339 UTC, "" without one that
  parses; the Integration reader also holds the sync's own parsed date to it.
- A multipart/digest part without a Content-Type is message/rfc822 (RFC 2046
  5.1.5), so it shows as an inline forward
  (`digest-child-without-content-type-is-rfc822`).
- Gmail's refusals of an XOAUTH2 sign-in: `NO [WEBALERT …]` or Gmail's "log in
  via your web browser" wording is a credential refusal (reauthorize), any other
  `[ALERT]` or bare `NO` without the SASL error challenge is temporary, and
  `[LIMIT]`/`[INUSE]` is a connection limit. They are
  `Protocol/provider-failure-v1/fixtures/imap-xoauth2-refusals.json`.
- Inline `cid:` images: every part's Content-ID is kept (`contentID` in the
  MIME corpus, e.g. `nested-signed-related-and-inline-rfc822`). Swapping
  `cid:` sources for the parts is the apps' reader view, with no Node twin.
- Purelymail's duplicate delivery (one Message-ID under more than one INBOX
  UID): `generic-duplicate-uids-keep-every-copy` pins the sync. A baseline page
  over the shared mailbox (UIDs 1 to 3, all the same message) returns every
  copy as its own upsert: three refs, one `rfcMessageID`, and a per-UID generic
  `providerStableID`. Nothing is folded or dropped, so a store learns every copy
  (one message row, every UID known, as the apps' `duplicateCopyUIDs`). Reading
  the whole mailbox ends the sweep: `lastUID` 3, `scanUID` 0, `hasMore` false.
  An action on the message acts on every copy:
  `generic-duplicate-uids-move-every-copy` and
  `generic-duplicate-uids-delete-every-copy` name the copy (`rawID` 1) and its
  duplicates (`duplicateRawIDs`, optional on a move or delete: 1 to 32 UIDs of
  the same mailbox), and the peer must see every one of them moved or deleted.
  The core moves or deletes them in the same UID command
  (`MoveOperation.Duplicates`, `DeleteOperation.Duplicates`); the apps move each
  after the first (`moveDuplicates` / `deleteDuplicates`). Which copies a
  message has is the store's to say.

`smtp-transcripts.json` also has `submitCases` (Spec A phase 3): transcripts of
the core's stateless `SubmitSMTP`, which every app send goes through since
P3-e. Each names its request (`security`: `implicitTLS`, `startTLS` or
`onThisMac`, the loopback plaintext of Proton Mail Bridge; `mechanism`: `plain`
or `xoauth2`; `credential`, the secret the `synthetic-v1` auth step carries:
`synthetic-v1` by default, `long-token-v1` a 2,560-byte Microsoft-sized token,
`angle-password-v1` the password `ab<cd>12`, each defined in the schema), a
byte script as above (an `implicitTLS` script opens with its
`tls` step, then the greeting), the `normalized` outcome, and the failure
`facts` the core reports (phase, SMTP code, enhanced code, RCPT address). They
have no semantic operation. Go replays every one through `SubmitSMTP`
(`TestVectorSMTPSubmitTranscripts`, which also requires the client to send
nothing after the script); the Integration target replays them through the
apps' `CoreSMTPClient` and the real core (the TLS fixture trusted by its own
certificate as a test anchor, `onThisMac` as plaintext loopback) and compares
`normalized` only. A case may carry `pending` (Protocol/README.md); none does
today. `Protocol/provider-failure-v1` maps their
outcomes to the core's `ProviderFailure` and the apps' Swift errors.

Credentials, authorization headers, usernames, and live endpoint overrides
are prohibited. Test peers use synthetic runtime credentials and local
loopback addresses only. Microsoft, Outlook, Office365, and Graph are outside
this fixture scope.

Gmail archive (spec A phase 4, decision 14, revised 2026-11-20): a Gmail archive
drops only the `\Inbox` label, so the message keeps its user labels. From INBOX
it is a `UID MOVE` to `[Gmail]/All Mail` (`gmail-archive-moves-inbox-to-all-mail`):
Gmail answers OK to `UID STORE … -X-GM-LABELS (\Inbox)` while INBOX is selected
but leaves the message in the Inbox, so archived mail came back on the next sync.
From any other mailbox (All Mail, a label) it removes the `\Inbox` label. Either
way the core reads the UIDs back (`UID FETCH … (UID X-GM-LABELS)`) and refuses an
archive the server acknowledged but didn't carry out. The test fake
(`providertest`) models Gmail's no-op.

## Calendar provider transcripts (P7-v4)

`fixtures/caldav-transcripts-v1.json` and `fixtures/google-calendar-transcripts-v1.json` are new-style vector files
(`kind` `provider-fixtures.vectors`, schema `vectors.schema.json`'s per-file `$defs`). Each case runs `input.steps`
(client operations: `collections`, `fetch` from no, the previous or a literal checkpoint, `get`, `put`, `create`,
`respond`, `respondPrepared`; Google also `exchange` and `revoke`) on one `core/calendar/caldav` or
`core/calendar/google` client, and `expect.steps` holds one outcome per step: the collections, the batch (resources,
`complete`, `reset`, the checkpoint's mode and token, and whether a fetch kept or replaced the generation), the
resource, or the error (its message chain, the calendar sentinels and delivery types it is, the status and backoff).
Google cases also pin every credential the client persisted (`persisted`).

`input.exchanges` are the HTTP request/answer pairs, recorded from each package's fakes
(`transcript_scenarios_test.go`, `PLAINPOST_VECTOR_CAPTURE=1`). The replay (a TLS server for CalDAV, a transport for
Google's fixed endpoints) serves them in order and fails a case whose client sends anything else: method, target,
the named headers (CalDAV: Authorization, Depth, Content-Type, If-Match, If-None-Match, If-Schedule-Tag-Match;
Google: Authorization, Content-Type, If-Match) and body must be the recorded ones, and every exchange must be used.
No real account was recorded. The fixtures hold placeholders, never values: `{{origin}}` (the replay server), `{{home-origin}}` (the same server under a second name, `https://example.com` on its port, for the CalDAV cross-host cases, whose `input.approvedOrigins` lists the origins the client may follow),
`{{basic-credentials}}`, `{{access-token-N}}`, `{{refresh-token-N}}`, `{{client-id}}`, `{{client-secret}}`,
`{{authorization-code}}`, `{{code-verifier}}`; the readers' `…HoldNoSecrets` tests check it.

## The device's Google Calendar path (P7-g1)

`fixtures/google-calendar-device-transcripts-v1.json` has the same envelope and exchange format. A Direct Google
account's calendar runs on the account's mail grant (decision 15): `core/engine/calendar.GoogleTokenSource` asks the
account engine's one refresher (`accounts.Engine.GoogleAccessToken`) and never refreshes or persists on its own. Each
case registers one account (its refresh token in a synthetic vault) and runs `input.steps`: `setup` (an existing-grant
setup, `setup.ModeExistingGrant`), `collections` and `fetch` on the account's calendar client, `mail` (the mail sync's
sign-in through the account engine, a fake IMAP attempt that may refuse the first token: `mailRefusesFirst`), and
`concurrent` (mail and collections at once). `expect` pins each step's outcome, its access problem (`access`:
`needsCalendarAccess` or `signInAgain`) and setup failure code, the number of token requests (`refreshes`: one
refresher serves mail and calendar), the account's state and its stored refresh token. The device's refresh sends no
client secret; the reader's `…HoldNoSecrets` test refuses one, as it refuses any `synthetic-` value.
