# Guarded Unraid upgrade and rollback approval packet

This runbook is preparation-only. It does not upgrade, rollback, restore, erase, transfer images, or mutate `root@192.168.1.2`. Repeat the committed read-only preflight through the Bitwarden SSH agent immediately before a new approval and stop on non-secret drift.

## Candidate evidence and import boundary

This checkout accepts no inherited current or candidate evidence. Each approval
must name an approved release commit of exactly 40 lowercase hexadecimal
characters and derive its evidence root as
`/private/tmp/plainpost-release-$approved_release_commit/build-a`; it may use
only evidence verified from a clean detached checkout at that exact commit.
Runnable manifest, archive, and semantic digests are all approval fields, not
values inherited from an earlier build. A/B OCI bytes legitimately differ.
Task 4 supplies OCI archives and runnable manifest digests, not approved
registry Compose references. The following blank exact references and
transport/import mapping block approval until independently supplied and
verified:

Before any transfer, apply the install packet's Task 4 evidence verification
boundary separately to the current and candidate approved release commits. It
rejects a non-hex commit, non-detached checkout, dirty checkout, or a `HEAD`
mismatch before it opens the derived evidence directory. This checkout is not
release evidence merely because it contains this runbook.

```text
target: root@192.168.1.2
approved_release_commit: ____
current release evidence: /private/tmp/plainpost-release-$approved_release_commit/build-a
current verified backup identifier: ____
prior rollback bundle: /mnt/cache/appdata/plainpost-sync-node/releases/____
prior rollback bundle manifest SHA-256: ____
prior API OCI SHA-256: ____
prior Node OCI SHA-256: ____
prior Compose SHA-256: ____
prior env SHA-256: ____
prior PostgreSQL init tree SHA-256: ____
prior image/import mapping: ____
prior import mapping SHA-256: ____
current Central Compose image ref: ____
current Node Compose image ref: ____
candidate Central Compose image ref: ____
candidate Node Compose image ref: ____
candidate versioned bundle: /mnt/cache/appdata/plainpost-sync-node/releases/____
candidate bundle manifest SHA-256: ____
candidate release evidence directory: ____
candidate approved release commit: ____
candidate semantic digest: ____
candidate API OCI SHA-256: ____
candidate Node OCI SHA-256: ____
candidate Compose SHA-256: ____
candidate env SHA-256: ____
candidate PostgreSQL init tree SHA-256: ____
candidate OCI-to-Compose transport/import mapping: ____
candidate import mapping SHA-256: ____
expected migration compatibility: ____
candidate requires Google Calendar: yes/no
candidate node-google-calendar-oauth-client-secret leaf verified (non-secret checks): yes/no/not-applicable
candidate PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID recorded in candidate env.unraid: yes/no/not-applicable
candidate PLAINPOST_NODE_FALLBACK_DNS recorded in candidate env.unraid (a non-loopback resolver: LAN router or public, never 127.x/::1; required from 2026-10-18): yes/no
private UID-owned 0600 and public recorded-policy checklist fields verified: yes/no
```

Each Compose image ref must be exact `name@sha256:<64 lowercase hex>`, and the mapping must bind archive, runnable manifest digest, and resulting Compose ref without claiming a registry push, pull, or load was performed by this work. Every blank blocks execution.

## Invariants carried into every approval

All roots remain outside `/mnt/user`: `/mnt/cache/appdata/plainpost-sync-node`, `/mnt/cache/appdata/plainpost-secrets`, `/mnt/cache/appdata/plainpost-public`, `/mnt/cache/appdata/plainpost-postgres`, `/mnt/cache/appdata/plainpost-node`, `/mnt/cache/appdata/plainpost-attachments`, `/mnt/cache/appdata/plainpost-backups`, and `/mnt/cache/appdata/plainpost-receipts`. Ports `18081` and `18443` are the only client ports; PostgreSQL/admin/metrics remain unpublished.

Bootstrap `postgres` owns `plainpost_central`, `plainpost_sync_node`, and Central schema `account`. `plainpost_central` and `plainpost_sync_node` do not own cluster objects; they have scoped CONNECT/USAGE/CREATE only. `plainpost_backup` is read-only. Reuse the complete private/public leaf tables, exact byte blanks, hashes, UID ownership, mode policy, and Node `node-master-key` exactly 32-byte requirement from `unraid-install.md`; no secret values are recorded here.

## Node runtime lock after an abrupt stop

The Node's single-process ownership token is a session-scoped PostgreSQL
advisory lock on one dedicated connection. PostgreSQL releases it only when
that session ends. If the Node container is killed or the host's network drops
abruptly, the server may not learn the client is gone: the backend survives as
a half-open session and keeps holding the lock. The replacement Node then
cannot acquire it, retries for about two minutes, exits non-zero, and the
restart policy starts another process that does the same, until the server
reaps the dead backend. Symptom: a restart loop with `/readyz` never becoming
ready, and no second Node actually running.

The reaping is server-side TCP keepalive, so the tunables are PostgreSQL's,
not the Node's. Set them in the database service (`postgresql.conf` or `-c`
flags) with a new approval:

- `tcp_keepalives_idle`, `tcp_keepalives_interval`, `tcp_keepalives_count` —
  together they bound how long a half-open session survives. All three default
  to `0`, meaning the operating system's values; on Linux that is roughly two
  hours before the first probe, so an untuned cluster can hold the lock for
  hours.
- `client_connection_check_interval` — lets a backend notice a dropped client
  while it is executing a query. It defaults to `0` (off) and does nothing for
  an idle session, so it complements the keepalive settings rather than
  replacing them.

Before changing anything, confirm no second Node process is actually running:
a live Node holding its own lock is correct behaviour, not a stuck session. A
Node that loses its lock detects the loss within one check interval plus the
check timeout (5 s + 15 s) and exits for a restart on its own.

## Troubleshooting a Node that does not become ready

These are read-only diagnostics plus one narrow repair; none needs the
maintenance lease or a stopped Node. Set up the `COMPOSE` array exactly as in
[erase](erase.md) first, then:

```bash
set -euo pipefail
: "${COMPOSE[0]:?set COMPOSE as in erase.md}"
# Readiness detail from the loopback admin listener; exits 1 while not ready.
"${COMPOSE[@]}" exec -T sync-node /plainpost-sync-node readyz || true
# Per-mailbox sync state: opaque IDs, roles, counts and error tags only.
"${COMPOSE[@]}" exec -T sync-node /plainpost-sync-node operations status
# Startup failures, liveness restarts and the startup doctor.
"${COMPOSE[@]}" logs --since 30m sync-node | grep -E 'startup stage failed|liveness threshold|startup doctor' || true
```

**Startup stage failures.** A failed startup stage always logs one Error line,
`startup stage failed` with `stage` (for example `initialize`,
`restore-recovery`, `activation-configure`, `restore-gate-ready`,
`runtime-run`) and `error_class` (`database_unreachable`,
`central_unavailable`, `tls`, `network`, `conflict`, `rejected`,
`restore_recovery`, `process_lock`, `erased`, `unavailable`,
`key_destroyed`, `key_not_provisioned`, `canceled`, `timeout`, `other`). The error text, which can carry host names and
addresses, is logged only with `PLAINPOST_NODE_STARTUP_DIAGNOSTICS=enabled`.
An identical failure repeats at most once a minute.

**Readiness.** `/readyz` is 200 while the sync runtime is running and the
client API admits requests. A mailbox that is blocked (its password changed),
retrying (its server unreachable) or still on its first sync does not make it
503: that mailbox's mail account reports `degraded` or
`authentication_required` to the app, the other accounts keep syncing, and the
admin detail below counts it by error tag.

**Admin readiness detail.** `readyz` prints the admin `/readyz` JSON, on both
200 and 503: `ready`; `failed_stage`, `error_class` and `since` while startup
is failed; `liveness_failing`; `runtime` (`started`, `running`,
`recovery_blocked`, `unconfigured`); `mailboxes` (`total`,
`baseline_incomplete`, and `blocked` and `retrying` counts by error tag, or
`mailboxes_error: unavailable` if the summary query failed); and `doctor`. It
carries no account, mailbox or host names. The client listener's `/readyz` is
unchanged.

**Startup doctor.** At boot the Node runs a background doctor that never
blocks or fails startup. It logs one `startup doctor warning` line per
problem (`check` and `detail`) and one `startup doctor finished` line with
the warning count. Checks: `dns_central` and `dns_public` (resolving Central
and `imap.gmail.com`), `central_tls` (Central's certificate `not_after`;
warns under 14 days, expired, or failing verification), `clock_skew` (local
clock against Central's `Date` header; warns over 2 minutes),
`disk_data_dir` and `disk_attachment_root` (warn under 1 GiB free),
`attachment_root` (a directory; its ownership and mount shape are validated
by the attachment store at startup, stage `attachment-start`), and
`gmail_oauth` and `google_calendar_oauth` (client ID and mounted secret file
present).

**Blocked mailboxes.** `operations status` prints a summary line and one line
per mailbox: `mail_account` (the mail account ID), `mailbox` (an opaque
handle), `role`, `baseline`, `failure_count`, `last_error`, `blocked`,
`next_attempt` and `last_success`. Only an `authentication` failure blocks a
mailbox; replacing the credential clears it. Any other failure the provider
reports as permanent (`tls`, `protocol`, `permission`, `resource_limit`,
`unsupported`) is retried three times on the ordinary backoff (at most five
minutes apart), then every six hours (`sync mailbox failed; retrying slowly`
with `retry_in`). A successful sync resets the count. An IMAP handshake that
the network breaks (reset, timed out) is `unavailable`, not `tls`. Only a
handshake the server or its certificate refuses, or one the server hangs up
on, is `tls`. After repairing the cause
otherwise, clear one mailbox or every mailbox of a mail account:

```bash
set -euo pipefail
: "${COMPOSE[0]:?set COMPOSE as in erase.md}"
: "${MAILBOX_HANDLE:?mailbox handle from operations status}"
"${COMPOSE[@]}" exec -T sync-node /plainpost-sync-node operations unblock-mailbox --mailbox "$MAILBOX_HANDLE"
# Or every mailbox of one mail account:
# "${COMPOSE[@]}" exec -T sync-node /plainpost-sync-node operations unblock-mailbox --account "$MAIL_ACCOUNT_ID"
```

It prints `changed=N`. It clears the block, failure count and next attempt
and keeps `last_error` as history. The worker parked on that mailbox
re-reads its checkpoint, so no restart is needed.

**Healthcheck and self-restart.** The container healthcheck probes `/healthz`.
It turns 503 once the Node has been continuously failed for 10 minutes: a
startup stage failure a restart could repair (`initialize`, restore
recovery, activation configuration, failing activation attempts, or the
Runtime stopping), or a Runtime that started but is not running. At the same
point the Node logs `node stayed unhealthy past the liveness threshold;
exiting for a restart` and exits non-zero. Docker restarts a container only
when its process exits (`restart: unless-stopped` ignores the unhealthy
state), so the exit is what brings a fresh process. Waiting for first
enrollment, a slow first sync, blocked or retrying mailboxes, blocked
durable recovery and an erased Node never trip it.

## PostgreSQL 18 major-cut boundary

The candidate uses the immutable PostgreSQL 18 image and the parent persistent
data root `/var/lib/postgresql`. The versioned `PGDATA` beneath that root is
validated by the shared fresh-major guard. This release is a fresh-major cut:
PostgreSQL 17 clusters are not opened in-place by PostgreSQL 18, and old-major
backup containers or manifests are rejected. A rollback is therefore an
image-and-bundle rollback only when the migration and backup evidence proves
compatibility; it is never an instruction to point PostgreSQL 18 at a PG17
data directory. See [backup/restore](backup-restore.md) for exact-major
capture, restore, and readiness rules.

## Upgrading to the tenant-aware Node (migrations 0070-0077)

Take and verify a backup (`operations backup`) before upgrading, and keep the
pre-upgrade image bundle.

- **Stop, then start; never overlap.** Migrations 0070-0072 change existing
  tables, so an older Node version cannot run on the result. Stop the old
  container, then start the new one; never run both against the same
  database. Each migration is its own transaction, applied in order by the new
  Node on its first start.
- **Plan a maintenance window.** The first start after this release rebuilds
  the primary keys and indexes of every table (migration 0071) to lead with the
  tenant column. In a synthetic rehearsal this took seconds (see the
  measurements below), but real hardware, disk and load can take much longer,
  so plan a maintenance window. Do not restart the container while the Node is
  starting up: during the migration the probe listeners are already up and
  `/readyz` returns 503 because the `startup` dependency is not ready. An
  interrupted migration rolls back and the next start repeats it from the
  beginning.
- **Disk headroom.** The 0071 key rebuild runs in one transaction. Keep free
  space of about twice the total index size plus WAL on the PostgreSQL volume.
  If it fails (for example, disk full), the transaction rolls back to the
  schema after 0070 and the Node stays unready until the cause is fixed and it
  is restarted.
- **Rollback is a restore.** After this release the database schema is ahead
  of the old binary (this release's schema is 0077). An earlier image refuses to start against it: its
  migration-ledger check at startup fails with "node database schema is ahead
  of embedded migrations". Do not point an older image at the upgraded
  database. Restore stays exact: a backup taken after the upgrade (a newer
  schema than the pre-upgrade release) does not restore under the pre-upgrade binary. Rolling back means
  restoring the pre-upgrade backup with the pre-upgrade binary, as described in
  the [backup/restore contract](backup-restore.md).
- **Manual `pg_dump`.** A manual `pg_dump` of the Node database, as
  `plainpost_sync_node` or `plainpost_backup`, needs `--enable-row-security`
  and `PGOPTIONS="-c plainpost.tenant_id=<id>"`. Connect straight to
  PostgreSQL, not through PgBouncer. Without them row-level security hides the
  tenant rows. `operations backup` does both for you.
  `operations status` does not print the tenant ID. On a self-hosted (single)
  database `<id>` is the installation tenant; print it as the bootstrap
  `postgres` superuser, connected to `plainpost_sync_node`:

  ```sql
  SELECT tenant_id FROM node_tenants WHERE installation;
  ```

  The query returns exactly one row.

**Measured upgrade time (synthetic data, not a real mailbox).** No real
self-hosted backup was available for this rehearsal. The figures below come
from a generated database: the repository's schema-0069 seed fixture plus
bulk rows (one account; messages with a roughly 2 KB body and a search
vector, one membership each), restored from a `pg_dump -Fc` backup into a
scratch PostgreSQL 18 and migrated 0069 to 0075 on an idle laptop-class host
(Apple silicon, container storage, single connection). Row counts of all 87
tables were identical before and after.

| Messages | Database before | Index size before -> after | Migration 0071 | All of 0070-0075 | WAL written |
| --- | --- | --- | --- | --- | --- |
| 100,003 (measured while the host was busy) | about 1.2 GB | 682 MB -> 690 MB | 1.2 s | 1.35 s | about 35 MB |
| 500,003 | 6.2 GB | 3.56 GB -> 3.60 GB | 3.3 s | 3.5 s | about 360 MB |

These figures cover the migrations only, not the Node process startup that
follows. Do not use them to size your window: plan from your own database
size, disk and load, and rely on the headroom rule above.

### Content sealing after the upgrade

After this release the Node seals (encrypts inside the database) existing
message bodies, drafts, draft uploads (a large draft's message bytes, in
pieces), user records and notification text in the background. It starts once the Node is running and
keeps working while mail syncs. On a self-hosted Node that uses a master key
file, `operations status` shows a `content sealing:` line:
`content sealing: <n> rows pending` until sealing finishes, then
`content sealing: complete`. Other setups do not show the line. If the count
stays above zero and the log also warns that rows could not be opened, those
rows are stuck: report it to support first. Restoring the pre-upgrade backup
is the last resort, because it discards every draft and record made since the
upgrade.

Disk use grows by roughly the size of those tables while sealing runs, because
each row is rewritten, and possibly more because sealed data does not
compress, plus WAL. PostgreSQL reclaims the old row versions through
autovacuum afterwards. Keep about twice that much free on the PostgreSQL
volume. An earlier image is refused after this release (see "Rollback is a
restore" above), so to go back, restore the pre-upgrade backup instead.

**Measured sealing time (synthetic data, not a real mailbox).** No real
self-hosted backup was available, so this rehearsal used a generated database:
the schema-0069 seed plus 60,003 messages with bodies of about 3 KB (a third
also with an HTML part), 601 drafts including one of about 34 MB, 12 pieces of
a draft attachment (5 MB), 8,001 user records and 6,000 notification events.
It was restored from a PostgreSQL backup (`pg_dump` custom format) into a
scratch PostgreSQL 18 (421 MB). It was not run with the packaged Node binary:
a test drove the Node's startup code and its sealing job with a master key
file, on a laptop-class host (Apple silicon, container storage, otherwise
idle), connected as the database superuser. The data had no operation records.
The first start, including migrations, took 0.7 seconds. `operations status`
then showed `content sealing: 74617 rows pending`, and sealing reached
`complete` after 35 seconds. The database grew from 421 MB to 820 MB by the
end. The mailbox and its counts in `operations status` were the same as the
data loaded, and ten sampled messages read back identically through the Node's
message reader (checked by hash). These figures come from a synthetic dataset
and are not a promise: real mailboxes, disks and load may be slower, so plan
from your own database size.

## Retired Central inputs (links-only Central)

Central now serves only links, the relay under a link and entitlements, from
one database. An upgrade from an older bundle removes these inputs; the new
`compose.unraid.yml` no longer mounts them and `validate-unraid-bundle.sh`
rejects an `env.unraid` that still sets them:

- private leaves `central-deletion-journal-database-url`,
  `account-online-keys.json`, `account-recovery-keys.json`,
  `session-access-keys.json`, `session-offline-keys.json` and
  `node-enrollment-replay-keys.json`;
- public leaves `apple-app-attest-roots.pem`, `session-offline-root.pub` and
  `session-manifest.json`;
- `env.unraid` entries `PLAINPOST_SESSION_OFFLINE_ROOT_KEY_ID`,
  `PLAINPOST_NODE_ENROLLMENT_CENTRAL_AUDIENCE` and every
  `PLAINPOST_NOTIFICATION_APP_ATTEST_*`.

Central's switch is `PLAINPOST_CENTRAL_LINKS=enabled` (it replaces
`PLAINPOST_ACCOUNT_BOOTSTRAP`). The PostgreSQL init no longer creates the
`deletion_journal` schema, but init runs only on an empty data directory: a
cluster created earlier keeps that schema until the operator drops it
(`DROP SCHEMA deletion_journal CASCADE` in `plainpost_central`, after the
pre-upgrade backup). Delete the retired leaves only after the new release is
healthy.

## Pre-upgrade Google Calendar provisioning (candidate releases that require it)

Skip this section when the candidate release does not require Google Calendar.
When it does, this checklist reuses `unraid-install.md`'s private-leaf and
owner-bootstrap conventions exactly: create the new leaf and env entry before
any `docker compose up` in the template below, verify both with non-secret
checks only, and never echo the secret value. No secret value is recorded in
this runbook.

Deploy the candidate Node before installing the matching Mac app: the
node-calendar-v1 capabilities result gained a required `google` field, so an
old app talking to a new Node, or a new app talking to an old Node, fails
capability decoding. Ordinary mail sync is unaffected either way.

```bash
# NOT-TO-EXECUTE: pre-upgrade Google Calendar leaf and env provisioning only;
# no secret values, no docker compose up.
set -euo pipefail
socket=____
candidate_env_unraid=____
secret_root=/mnt/cache/appdata/plainpost-secrets
leaf="$secret_root/node-google-calendar-oauth-client-secret"
ssh_ro=(-o StrictHostKeyChecking=yes -o BatchMode=yes -o ClearAllForwardings=yes -o ForwardAgent=no -o RequestTTY=no -o ConnectTimeout=10)
[[ "$socket" != ____ && "$candidate_env_unraid" != ____ ]] || exit 64
# Create the empty leaf with its final ownership and mode first; the value is
# supplied out of band through the approved secret channel afterward and is
# never printed, logged, or placed in command history.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "test ! -e '$leaf' && install -m 0600 -o 65532 -g 65532 /dev/null '$leaf'"
# Out of band: write the single-line, no-trailing-newline client secret into
# "$leaf", then continue.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "! grep -q '^PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID=' '$candidate_env_unraid'"
# Out of band: add PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID=<non-secret
# client ID> to the candidate env.unraid, then continue.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "grep -Eq '^PLAINPOST_NODE_GOOGLE_CALENDAR_OAUTH_CLIENT_ID=.+$' '$candidate_env_unraid'"
# Non-secret verification only: ownership, mode, byte-length, and no trailing
# newline (tail -c1). No secret byte is printed.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "leaf_mode_owner=\$(stat -c '%a:%u:%g' '$leaf') && [[ \"\$leaf_mode_owner\" == '600:65532:65532' ]] && leaf_bytes=\$(wc -c < '$leaf') && [[ \"\$leaf_bytes\" -gt 0 ]] && [[ \"\$(tail -c1 '$leaf' | od -An -tx1 | tr -d ' ')\" != '0a' ]]"
```

Both checks above must pass before the `up -d` step in the compatible-upgrade
template runs.

## NOT-TO-EXECUTE command templates

These templates are part of a future approval packet only. Resolve every `____` before seeking approval. They neither generate secrets nor authorize a remote action now.

```bash
# NOT-TO-EXECUTE: compatible upgrade only.
set -euo pipefail
socket=____
prior_rollback_bundle=/mnt/cache/appdata/plainpost-sync-node/releases/____
candidate_bundle=/mnt/cache/appdata/plainpost-sync-node/releases/____
prior_bundle_manifest_sha256=____
prior_api_oci_sha256=____
prior_node_oci_sha256=____
prior_import_mapping_sha256=____
candidate_bundle_manifest_sha256=____
candidate_api_oci_sha256=____
candidate_node_oci_sha256=____
candidate_import_mapping_sha256=____
release_bundle_pattern='^/mnt/cache/appdata/plainpost-sync-node/releases/[0-9a-f]{40}$'
sha256_pattern='^[0-9a-f]{64}$'
ssh_ro=(-o StrictHostKeyChecking=yes -o BatchMode=yes -o ClearAllForwardings=yes -o ForwardAgent=no -o RequestTTY=no -o ConnectTimeout=10)
scp_ro=(-o StrictHostKeyChecking=yes -o BatchMode=yes -o ClearAllForwardings=yes -o ForwardAgent=no -o ConnectTimeout=10)
[[ "$socket" != ____ && "$prior_rollback_bundle" =~ $release_bundle_pattern && "$candidate_bundle" =~ $release_bundle_pattern && "$prior_rollback_bundle" != "$candidate_bundle" && "$prior_bundle_manifest_sha256" =~ $sha256_pattern && "$prior_api_oci_sha256" =~ $sha256_pattern && "$prior_node_oci_sha256" =~ $sha256_pattern && "$prior_import_mapping_sha256" =~ $sha256_pattern && "$candidate_bundle_manifest_sha256" =~ $sha256_pattern && "$candidate_api_oci_sha256" =~ $sha256_pattern && "$candidate_node_oci_sha256" =~ $sha256_pattern && "$candidate_import_mapping_sha256" =~ $sha256_pattern ]] || exit 64
# The immutable prior rollback bundle is verified before candidate transfer.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "test -d '$prior_rollback_bundle' && test -f '$prior_rollback_bundle/compose.unraid.yml' && test -f '$prior_rollback_bundle/env.unraid' && test -d '$prior_rollback_bundle/postgres/init' && test -f '$prior_rollback_bundle/SHA256SUMS' && test -f '$prior_rollback_bundle/image-import-mapping.txt' && test \"\$(sha256sum '$prior_rollback_bundle/SHA256SUMS' | cut -d ' ' -f 1)\" = '$prior_bundle_manifest_sha256' && test \"\$(sha256sum '$prior_rollback_bundle/image-import-mapping.txt' | cut -d ' ' -f 1)\" = '$prior_import_mapping_sha256' && cd '$prior_rollback_bundle' && sha256sum -c SHA256SUMS && test \"\$(sha256sum '$prior_rollback_bundle/plainpost-api.oci.tar' | cut -d ' ' -f 1)\" = '$prior_api_oci_sha256' && test \"\$(sha256sum '$prior_rollback_bundle/plainpost-sync-node.oci.tar' | cut -d ' ' -f 1)\" = '$prior_node_oci_sha256' && grep -Fx 'PLAINPOST_BUNDLE_ROOT=$prior_rollback_bundle' '$prior_rollback_bundle/env.unraid'"
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "test ! -e '$candidate_bundle' && install -d -o root -g root -m 0755 '$candidate_bundle'"
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -p -- ____/plainpost-api.oci.tar ____/plainpost-sync-node.oci.tar root@192.168.1.2:"$candidate_bundle"/
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -pr -- ____/bundle/. root@192.168.1.2:"$candidate_bundle"/
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "test -f '$candidate_bundle/compose.unraid.yml' && test -f '$candidate_bundle/env.unraid' && test -d '$candidate_bundle/postgres/init' && test -f '$candidate_bundle/SHA256SUMS' && test -f '$candidate_bundle/image-import-mapping.txt' && test \"\$(sha256sum '$candidate_bundle/SHA256SUMS' | cut -d ' ' -f 1)\" = '$candidate_bundle_manifest_sha256' && test \"\$(sha256sum '$candidate_bundle/image-import-mapping.txt' | cut -d ' ' -f 1)\" = '$candidate_import_mapping_sha256' && cd '$candidate_bundle' && sha256sum -c SHA256SUMS && test \"\$(sha256sum '$candidate_bundle/plainpost-api.oci.tar' | cut -d ' ' -f 1)\" = '$candidate_api_oci_sha256' && test \"\$(sha256sum '$candidate_bundle/plainpost-sync-node.oci.tar' | cut -d ' ' -f 1)\" = '$candidate_node_oci_sha256' && grep -Fx 'PLAINPOST_BUNDLE_ROOT=$candidate_bundle' '$candidate_bundle/env.unraid'"
# Run this docker load only after approved transport/import mapping and all bundle/archive checks prove the candidate Compose refs.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker load -i '$candidate_bundle/plainpost-api.oci.tar' && docker load -i '$candidate_bundle/plainpost-sync-node.oci.tar'"
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker compose --project-name plainpost-sync-node --env-file '$candidate_bundle/env.unraid' -f '$candidate_bundle/compose.unraid.yml' up -d"

# NOT-TO-EXECUTE: image rollback only when migration-compatible.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker load -i '$prior_rollback_bundle/plainpost-api.oci.tar' && docker load -i '$prior_rollback_bundle/plainpost-sync-node.oci.tar'"
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker compose --project-name plainpost-sync-node --env-file '$prior_rollback_bundle/env.unraid' -f '$prior_rollback_bundle/compose.unraid.yml' up -d"

# NOT-TO-EXECUTE: post-change acceptance.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker compose --project-name plainpost-sync-node --env-file '$candidate_bundle/env.unraid' -f '$candidate_bundle/compose.unraid.yml' ps"
```

`compose ps` is liveness/read-only probes only, not Task 6 acceptance.

Do not reverse a forward-only migration. Backup, restore, and data-restoring
rollback remain unavailable until the [backup/restore contract](backup-restore.md)
integration handoff is complete; a current backup identifier is an approval
prerequisite, not proof that restoration is implemented. The repaired
Tailscale listener and Central-origin contracts are not blockers; the
remaining blocker is the in-process operations assembly and its release
acceptance. Do not execute any template without a new explicit approval
covering the exact target, paths, images, mapping, backup identifier, and
commands.
