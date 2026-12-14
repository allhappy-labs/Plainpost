# direct-sync-holds-v1

A Direct IMAP sync honours the changes held for its account (client-runtime design
`docs/plans/2026-11-19-client-runtime-design.md`, §2.2 item 5, slice A3): the Node mirror's hold rule
(`core/store/sqlite/node_confirmed.go`) applied to IMAP pages, so the first sync after an offline archive doesn't bring
the row back. The rule lives in `core/store/sqlite/direct_holds.go` and runs inside each page's transaction
(`CommitSyncPage`, `RecordMailboxGeneration`, `MembershipUIDs`).

| Fixture | Pins | Reader |
|---|---|---|
| `fixtures/holds-v1.json` | an IMAP pass's listing × a held change → the stored copies, the coordinates still held and the held star | `core/store/sqlite` (`TestVectorDirectSyncHolds`) |

**Go only.** There is no Swift reader: the apps' Swift sync is gone, and the core is the only Direct sync.

## The rule

- A coordinate (path, UIDVALIDITY, UID) a shown or confirmed change took out is held. A page of that mailbox
  generation that still lists it leaves it out, and its flags too. The page that reports it expunged ends that
  coordinate's hold; so does the mailbox's next generation (a changed UIDVALIDITY). `MembershipUIDs` counts a held UID
  as stored, so a reconcile neither reads it again as missing nor misses its expunge.
- While the change hasn't settled (its `mail_queued_changes` row is there), the message stays out of every mailbox it
  was taken out of, whatever UID lists it: a mailbox whose UIDVALIDITY changed before the change left lists it anew.
- A held star shows over a page's flags for any copy; a page whose flags agree ends the hold.
- Gmail archives by dropping `\Inbox`: only the INBOX coordinate is held, and the All Mail copy keeps syncing.
- A change's local placeholder (UIDVALIDITY 0) survives its folder's generation change and goes when the provider's
  copy arrives.

## Case shape

The envelope and case keys are `Protocol/README.md`'s; `vectors.schema.json` pins `input` (the account's folders and
messages, one change and its state, the pages) and `expect` (the store after the change is shown and after each page).
Each case's change is shown as the router shows it (`ShowQueuedMailChange`), then settled (`confirmed`) or withdrawn
(`withdrawn`) or left (`pending`); each page is committed as the device sync commits it (`RecordMailboxGeneration`,
then `CommitSyncPage`), and `membership` is what `MembershipUIDs` answered for the page's mailbox generation before it.
