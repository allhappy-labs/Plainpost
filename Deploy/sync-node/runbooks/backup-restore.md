# Sync Node backup and restore

This procedure operates the deployed Linux Compose stack. It uses only the
Node's encrypted backup container and the same coordinator used during daemon
startup. It never writes keys, provider credentials, or plaintext mail to the
host or to an environment file.

```bash
set -euo pipefail
: "${STACK_DIR:?absolute directory containing compose.unraid.yml}"
: "${ENV_FILE:?absolute non-secret environment file}"
: "${HOST_BACKUP_PATH:?absolute encrypted backup path under the private backup mount}"
: "${BACKUP_DIGEST:?lowercase 64-character SHA-256 digest}"
: "${NODE_READY_URL:?HTTPS Node origin used for the final readiness probe}"
COMPOSE=(docker compose --project-name plainpost-sync-node --env-file "$ENV_FILE" -f "$STACK_DIR/compose.unraid.yml")
[[ "$STACK_DIR" = /* && "$ENV_FILE" = /* && "$HOST_BACKUP_PATH" = /mnt/cache/appdata/plainpost-backups/* ]]
test -d "$STACK_DIR"; test -f "$STACK_DIR/compose.unraid.yml"
test -f "$HOST_BACKUP_PATH"
test "$(stat -c '%a' "$HOST_BACKUP_PATH")" = 600
test "$(sha256sum "$HOST_BACKUP_PATH" | cut -d ' ' -f 1)" = "$BACKUP_DIGEST"
```

The Node uses a separate encrypted backup root and backup encryption key. The
Node database role, backup role, restore-admin role, and restore-stage role
are separate mounted-file authorities. PostgreSQL is not published by Compose.
The PostgreSQL 18 persistent owner mounts `/var/lib/postgresql`, not the
versioned `/var/lib/postgresql/data` child. This is a fresh-major cut: a
PostgreSQL 17 data directory is never opened in-place by PostgreSQL 18.
The backup key is distinct from the master key, database passwords, Central
keys, TLS keys, and provider credentials.

## Online backup

The authenticated native settings action calls `POST /v1/operations/backup`.
Only an admin device may start it; a member device gets `403 unauthorized`
(owner decision 2026-11-20). The operator's local `plainpost-sync-node
operations backup` command is a separate path that needs no device.
Do not start a second Node or invoke `pg_dump` directly. The coordinator drains
writers, streams the PostgreSQL 18 custom dump into the encrypted container,
captures attachment digests, verifies the receipt, and returns `verified`.

## Backup limits

Capture, verification and restore share one set of limits, derived from
`PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES`, so a backup the Node reports
`verified` is one its own restore accepts. A backup over a limit fails at
capture (stage `manifest_finalize`) and is never published.

| Limit | Value |
|---|---|
| Attachments, total | the quota + quota/16,384 (ciphertext overhead) + 128 MiB (1 KiB per possible manifest entry) |
| `postgres.dump` | 32 GiB |
| Whole backup (restore's payload cap) | the attachment limit + 32 GiB |
| Manifest entries | 131,072 (one per attachment file, plus the dump) |
| Encoded manifest | 32 MiB |

Startup refuses a quota whose limits would pass 2^63 − 1 bytes, the largest
size a restore can stage; the error names the largest accepted quota. A restore
needs free space for the whole backup under the restore-stage directory
(`<data dir>/restore-stages`) as well as the active data.
Before 2026-11 the limits were fixed (256 MiB of attachments, 512 MiB in all,
4,096 entries), whatever the quota; a backup taken by such a binary that passed
them could be reported verified yet be refused at restore. Take a new backup
after upgrading.

## Offline restore

Restore is local-operator-only. Stop the daemon and use the image entrypoint;
the container path is fixed to `/var/lib/plainpost/backups/<filename>` and the
entrypoint is exactly `/plainpost-sync-node`.

```bash
set -euo pipefail
: "${CONTAINER_BACKUP_PATH:=/var/lib/plainpost/backups/$(basename "$HOST_BACKUP_PATH")}"
[[ "$CONTAINER_BACKUP_PATH" = /var/lib/plainpost/backups/* ]]
"${COMPOSE[@]}" stop sync-node
restart_node() { "${COMPOSE[@]}" start sync-node; }
trap restart_node EXIT
# The image command owns the single confirmation prompt. Do not pre-read the
# digest here; that would consume one confirmation and make the command ask
# twice.
"${COMPOSE[@]}" run --rm --no-deps \
  --volume "$HOST_BACKUP_PATH:$CONTAINER_BACKUP_PATH:ro" \
  --entrypoint /plainpost-sync-node sync-node operations restore \
  --backup "$CONTAINER_BACKUP_PATH" --digest "$BACKUP_DIGEST"
"${COMPOSE[@]}" start sync-node
curl --fail --silent --show-error "$NODE_READY_URL/readyz" >/dev/null
trap - EXIT
```

The command resolves the durable active references before opening the local
database or activation state, uses only the local activation and reference
authorities, and refuses stale, malformed, or mismatched data. It never
constructs a Central/network cleanup client. It stages new
database and attachment resources, switches references transactionally, and
retires the old generated resources before clearing its journal. A failure
before either reference switch leaves the old active data intact. A failure
after a switch leaves the durable journal in place; startup resumes forward
from that exact phase and never guesses or manually rolls back the reference.

## Backups and content sealing

Backups taken before content sealing completes (`operations status` shows
`content sealing: <n> rows pending`) still hold message content that is not yet
sealed (the backup file itself is still encrypted) until those backups age out.
Unsealed remnants also stay in the PostgreSQL data files after sealing, until
the space is reused. To remove them, run `VACUUM FULL node_message_bodies,
node_drafts, node_draft_upload_chunks, node_operations, node_user_records,
node_notification_events` in a maintenance window, only after `operations
status` shows `content sealing: complete`, and with the Node stopped. It takes
an ACCESS EXCLUSIVE lock on each of those tables while it runs, which blocks
every read and write of them, and needs free disk space for a full copy of
them. Run it with `psql`
as the database owner role, connected to the `plainpost_sync_node` database.

## Evidence and boundaries

Node backup boundary: the encrypted Node database snapshot, Node-managed
attachments, and Node operation receipt. Central backup boundary: Central
link data (schema `account`) and its separate credentials. The verified backup ID,
backup digest, account identity, trust epoch/head, and complete migration ledger
are required evidence. PostgreSQL 18 client tools are fixed in the image, and
the capture manifest records major 18. Restore rejects PostgreSQL 17 and
PostgreSQL 19 clients or manifests, as well as malformed or mismatched
versions. Encrypt before any persistent write and remain offline before
readiness. Migrations are forward-only. Any rollback requires the exact prior
image, immutable bundle, and verified backup. wrong key, wrong account, wrong trust
identity, or external cleanup remains `operator_action_required`.

Record the exact source commit, image digest, backup digest, account/node/trust
identity, migration authority, and readiness result. `verified` means the
cryptographic receipt is present and fresh; missing or unverifiable receipts
leave update status `blocked`. Provider-hosted mail, Central data, external
snapshots, copied keys, and immutable object versions are outside this local
erase/restore boundary and require separate operator action.

The local release evidence must also record the in-process command/API
assembly against the Node binary and PostgreSQL 18 client tools, including the
one-off Compose profile/job and the backup/restore/rollback acceptance matrix.
It must identify the exact source commit and release manifests; this runbook
does not claim that those final artifacts have been produced.
The historical integration record says: Integrate Wave 1B through `e21fd922ff9b999eb441dfdafdcd3ceadec3b6fa` only with the in-process command/API assembly evidence above.
