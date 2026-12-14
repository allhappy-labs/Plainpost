# Account data export (`data_export.v1`)

A Node that lists `data_export.v1` in `/v1/capabilities` (every Node does) answers
`GET /v1/account/data-export` with everything it holds for the account that the person
can read back, as one document. The app writes the file as it receives it (GDPR Art. 20).

## Route

- `GET /v1/account/data-export`, no body, ordinary signed-session admission. Only an admin
  device of the account may ask (owner decision 2026-11-20; team-foundations design §2.4): in
  a team tenant the export holds every person's mail, not just the asker's. A member device,
  a device without a role, or one whose role the Node does not know gets `403` with category
  `unauthorized`, before the Node reads anything or takes an export slot. There is no
  operator path to the export, and an agent grant can never ask for it.
- `200 application/json` with `Cache-Control: no-store`. The body is the canonical document
  below, at most 7 MiB (`7340032` bytes). The app reads at most 8 MiB, which leaves 1 MiB for
  transport framing.
- Only one export per account runs in a Node process at a time. A second request while one
  runs gets `503 unavailable`; the app retries later.
- Over the cap the Node answers `409` with category `conflict` and reason
  `data_export_too_large` (see `errors.md`). It never sends a truncated or oversized
  document. An account with more than about 7 MiB of user records cannot export until a
  paged export exists.

## Document

Canonical JSON: keys sorted, camelCase, no insignificant whitespace, times as
`YYYY-MM-DDTHH:MM:SSZ`. Every member is always present; an empty list is `[]`. The schema is
`$defs/dataExport` in `node-sync-platform.schema.json`; vectors are in
`fixtures/data-export-v1.json`.

| Member | Content |
| --- | --- |
| `kind` | `node-account.data-export.v1` |
| `exportedAt` | When the Node built the document. |
| `userRecords` | Live (not deleted) user records, ordered by `recordKind` then `recordID`: `payload` (the record's JSON object, keys sorted, numbers as written; not base64 as in the sync family, so the file is readable), `recordID`, `recordKind`, `revision` (decimal string). |
| `conversationObjects` | Live conversation objects (`conversation-objects-v1`), every person's (the export is admin only), ordered by `scope` (its bytes) then `objectID`: `conversationKey`, `createdAt`, `keys`, `objectID`, `objectKind`, `owner`, `payload` (the kind's JSON as unpadded base64url, as in the envelope: an unknown kind's payload is opaque), `revision` (decimal string), `scope`, `updatedAt`, `visibility`. Not the writes' actors. |
| `pendingJobs.scheduledSends` | Scheduled sends not yet sent: `id`, `dueAt`, `logicalMailboxID`, `state` (`scheduled` or `running`). Not the message. |
| `pendingJobs.followUps` | "Remind me if no reply" waiting (`state` `pending` or `due`): `id`, `dueAt`, `logicalMailboxID`, `recipient`, `subject`. |
| `pendingJobs.snoozes` | Snoozes that have not ended (`awaiting_folder`, `active`, `returning`): `id`, `threadID`, `wakeAt`, `logicalMailboxID`, `sender`, `subject`, `state`. |
| `pendingJobs.reminders` | Active jobs of any other kind than the three above: `id`, `kind`, `dueAt`, `logicalMailboxID`, `state`. Always `[]` today; it is there so a later reminder kind needs no wire change. |
| `accounts` | Each mail account, ordered by `id` bytes: `id` (logical mailbox, base64url), `provider` (`gmail` or `generic`), `address` (the provider identity, or `""` for a generic account without one), `settings.primary`, `settings.assignments` (`path` and `role` of each assigned folder). |
| `searchSettings` | The `node-sync.search-settings.v1` object, `kind` included. |

## Reading it

A reader validates the envelope (everything except the contents of each `payload`) against the
schema, and checks each `payload` only as a JSON object. A payload string may contain `\u0000`,
which the platform parser would refuse, so a reader must not run the payloads through it.

## Limits

A process serves at most 2 exports at once, across accounts; one more gets `503 unavailable`,
as a second export of the same account does.

## What it never holds

No provider credentials or tokens, no message bodies or RFC 5322 bytes, no attachments, no
drafts. A scheduled send, follow-up or snooze is listed by its timing and the fields above,
never by its content.
