# Guarded Unraid install approval packet

This is preparation only. It does not authorize or execute remote work. Before
any approval, run the committed `preflight-unraid-readonly.sh` against
`root@192.168.1.2` with the operator-selected Bitwarden SSH agent socket, and
stop on any non-secret fact drift.

The rendered environment names one production trust authority:
`PLAINPOST_ACCOUNT_OFFLINE_ROOT_KEY_ID=plainpost-root-prod-2026-09`, which signs
the key manifest Central and the Node both mount. Verify it before any install
or upgrade.

## Operator-supplied release evidence

This checkout accepts no inherited release evidence. A later approval must
supply an approved release commit: exactly 40 lowercase hexadecimal characters,
with its verified evidence rooted at
`/private/tmp/plainpost-release-$approved_release_commit/build-a`. Record the
following values only after release verification for that exact commit:

| Image | Runnable manifest digest |
| --- | --- |
| Central API | `____` |
| Sync Node | `____` |

| build-a OCI archive | SHA-256 |
| --- | --- |
| `plainpost-api.oci.tar` | `____` |
| `plainpost-sync-node.oci.tar` | `____` |

Required semantic digest: `____`. A/B OCI bytes legitimately differ; their
semantic comparison, not archive byte identity, is the reproducibility gate.
Never substitute a tag, rebuilt archive, or an image listed only by revision
label.

### Task 4 evidence verification boundary

A fresh re-verification runs only from an operator-selected clean detached
checkout whose `HEAD` exactly equals the approved release commit. The current
checkout is not release evidence and must not be represented as able to verify
an artifact merely because it contains this packet. Do not create a worktree
from this packet; supply an existing operator-selected checkout path.

```bash
# NOT-TO-EXECUTE: evidence re-verification only; no worktree creation.
set -euo pipefail
approved_release_commit=____
release_checkout=____
approved_release_commit_pattern='^[0-9a-f]{40}$'
release_evidence="/private/tmp/plainpost-release-${approved_release_commit}/build-a"
[[ "$approved_release_commit" =~ $approved_release_commit_pattern ]] || exit 64
[[ "$(git -C "$release_checkout" rev-parse HEAD)" == "$approved_release_commit" ]]
if git -C "$release_checkout" symbolic-ref -q HEAD >/dev/null; then exit 64; fi
[[ -z "$(git -C "$release_checkout" status --porcelain)" ]]
bash "$release_checkout/Deploy/sync-node/scripts/verify-release.sh" "$release_evidence"
```

## Remote layout and database boundary

All paths are physical-cache roots, are created only after specific approval,
and remain outside `/mnt/user`:

The immutable deployment payload always lives in a versioned release subdirectory
under the bundle parent; the parent itself is never a mutable
Compose bundle.

| Purpose | Exact remote path |
| --- | --- |
| Immutable bundle parent | `/mnt/cache/appdata/plainpost-sync-node` |
| Immutable release bundle | `/mnt/cache/appdata/plainpost-sync-node/releases/____` |
| Private leaves | `/mnt/cache/appdata/plainpost-secrets` |
| Public trust material | `/mnt/cache/appdata/plainpost-public` |
| PostgreSQL data | `/mnt/cache/appdata/plainpost-postgres` |
| Node state | `/mnt/cache/appdata/plainpost-node` |
| Node attachments | `/mnt/cache/appdata/plainpost-attachments` |
| Encrypted backups | `/mnt/cache/appdata/plainpost-backups` |
| Non-secret receipts | `/mnt/cache/appdata/plainpost-receipts` |

Central listens on its Tailscale IPv4 at `18081` and serves the host-local
Cloudflare Tunnel on `127.0.0.1:18081`; Sync Node remains Tailscale-only on
`18443`. The Node reaches Central at the public origin set in the bundle
environment file's `PLAINPOST_NODE_CENTRAL_API_URL` (today
`https://plainpost-api.olhapi.com`, through the tunnel). It must be the
canonical https origin the apps are built with (their `PLAINPOST_CENTRAL_ORIGIN`
build setting): no trailing slash, path or `:443`, lowercase host.
PostgreSQL, admin, and metrics have no published host port. Bootstrap
`postgres` owns databases `plainpost_central` and `plainpost_sync_node`, and
the `account` schema in `plainpost_central`.
`plainpost_central` and `plainpost_sync_node` do not own cluster objects: each
gets scoped CONNECT/USAGE/CREATE only in its assigned database/schema.
`plainpost_backup` is read-only. No application role crosses databases.

The Sync Node resolves through MagicDNS first, for the tailnet's own names, then
through `PLAINPOST_NODE_FALLBACK_DNS` for public names: IMAP/SMTP servers and Google.
On a host that doesn't use Tailscale DNS (`tailscale dns status` says "Tailscale DNS:
disabled"), MagicDNS answers SERVFAIL for public names, and without the fallback no
mail account can be added to the Node. Set it to a non-loopback resolver the
container can reach: the LAN router (for example the host's gateway) or a public
resolver such as `1.1.1.1`. Never use `127.x.x.x` or `::1`: inside the container
that is the container itself, not the host's resolver. The host's first `nameserver`
in `/etc/resolv.conf` is often loopback on Unraid, so check it before copying it. The
bundle validation (`scripts/validate-unraid-bundle.sh`) rejects loopback, link-local,
multicast, unspecified and tailnet (`100.64.0.0/10`) addresses.

The Cloudflare Tunnel route for the public Central hostname must use the
following origin settings, substituting the deployed MagicDNS hostname from
`PLAINPOST_TAILSCALE_HOSTNAME` for the example value:

```yaml
service: https://127.0.0.1:18081
originRequest:
  originServerName: plainpost-unraid.tail1234.ts.net
  noTLSVerify: false
```

The loopback publication is exclusively for this host-local tunnel. Keep
certificate verification enabled; do not route the tunnel to the Tailscale IP,
a LAN address, or a wildcard listener.

## Private leaf checklist

Create no material from this document. Every private leaf is UID-owned and
mode `0600`; every blank is an offline verified expected byte-length field.
A blank blocks execution. The packet contains no secret value, URL, key,
certificate, or content.

The inventory is exactly 22 private leaves after adding the owner-bootstrap
verifier and the Google Calendar OAuth client secret.
The public inventory is exactly six files.

| Leaf filename | Consuming UID | Verified expected bytes |
| --- | ---: | --- |
| `postgres-superuser-password` | `70` | `____` (32–128 accepted) |
| `postgres-server.key` | `70` | `____` |
| `central-db-password` | `70` | `____` (32–128 accepted) |
| `node-db-password` | `70` | `____` (32–128 accepted) |
| `backup-db-password` | `70` | `____` (32–128 accepted) |
| `restore-admin-db-password` | `70` | `____` (32–128 accepted) |
| `restore-stage-db-password` | `70` | `____` (32–128 accepted) |
| `central-database-url` | `65532` | `____` |
| `central-rate-limit-pepper` | `65532` | `____` (at least 32) |
| `central-notification-token-keyring` | `65532` | `____` (one to four `version:base64raw-32-byte-key` lines) |
| `central-apns-signing-key.p8` | `65532` | `____` |
| `central-tls.key` | `65532` | `____` |
| `account-identity-pepper` | `65532` | `____` |
| `account-pagination-keys.json` | `65532` | `____` |
| `node-database-url` | `65532` | `____` |
| `node-restore-admin-database-url` | `65532` | `____` |
| `node-restore-stage-database-url` | `65532` | `____` |
| `node-master-key` | `65532` | exactly 32 |
| `node-backup-key` | `65532` | exactly 32 |
| `node-tls.key` | `65532` | `____` |
| `node-bootstrap-verifier.json` | `65532` | `____` |
| `node-google-calendar-oauth-client-secret` | `65532` | `____` (Google Cloud Desktop-app client secret, one line) |

## Owner-bootstrap credential preparation

Prepare the pair on the trusted Mac before any Unraid mutation. Create a new,
exclusive release record such as
`<your credentials folder>/Plainpost/Unraid/records/<release>/owner-bootstrap/`.
Its parent record and `owner-bootstrap` directory are mode `0700`; both generated
files remain mode `0600`. The inputs are the current Node's read-only public
`installation-identity.json` and exact `https://<MagicDNS>:18443` origin.
Run the `provision-owner-bootstrap.py` from the verified release packet as
`provision-owner-bootstrap.py <installation-identity.json> https://<MagicDNS>:18443 <new-dir>`.
It writes a v3 Server Setup file (the `.plainpostserver` profile) and its
verifier, both with `purpose` `genesis`: the file creates a new Node account.
`--purpose replace` is for replacing a lost Node; the apps do not accept that
file yet.
Retain the `.plainpostserver` profile only in this protected local record for app import.
Transfer only `node-bootstrap-verifier.json` to the Unraid private-leaf root,
then apply owner `65532:65532` and mode `0600`. Never copy the profile, capability,
or verifier bytes into `env.unraid` or command history. Record only the tool's
redacted filenames and SHA-256 receipt in the release record.

After the Node starts, open the Server Setup file on the iPhone. It creates the
Node account and makes the iPhone its first device. Join the Mac by code from
the iPhone's Add a Device. Then add the mailboxes again. To get notifications,
choose Turn On in the apps; that links the Node to Central for push.

## Public leaf checklist

Record expected byte count, SHA-256, owner, and mode for every public leaf;
do not place a private counterpart under the public root.

| Public leaf filename | Consumer and mode policy | Expected bytes | SHA-256 |
| --- | --- | --- | --- |
| `postgres-ca.pem` | root:root mode `0444`; PostgreSQL/Central/Node trust input | `____` | `____` |
| `postgres-server.crt` | root:root mode `0444`; PostgreSQL public certificate | `____` | `____` |
| `central-tls.crt` | root:root mode `0444`; Central public certificate | `____` | `____` |
| `node-tls.crt` | current Node exception: UID `65532`, mode `0600` | `____` | `____` |
| `account-offline-root.pub` | root:root mode `0444`; single-link public input | `____` | `____` |
| `account-manifest.json` | root:root mode `0444`; single-link public input | `____` | `____` |

## Exact approval fields

```text
target: root@192.168.1.2
approved_release_commit: ____
release evidence: /private/tmp/plainpost-release-$approved_release_commit/build-a
central runnable digest: ____
node runnable digest: ____
semantic digest: ____
verified backup identifier: ____
preflight report digest: ____
secret length checklist complete: yes/no
Central Compose image ref: ____
Node Compose image ref: ____
transport/import mapping: ____
initial versioned bundle: /mnt/cache/appdata/plainpost-sync-node/releases/____
initial bundle manifest SHA-256: ____
initial API OCI SHA-256: ____
initial Node OCI SHA-256: ____
initial import mapping SHA-256: ____
```

The Central Compose image ref and Node Compose image ref each need exact
`name@sha256:<64 lowercase hex>` values accepted in a later approval. Task 4
supplies OCI archives and runnable manifest digests, not approved registry
references. Until the transport/import mapping binds each archive and runnable
manifest digest to the exact Compose image ref, deployment approval is blocked.

## NOT-TO-EXECUTE mutation, rollback, and acceptance templates

These are exact templates for a future approval request, not commands to run
now. They describe what would mutate only after every `____` is resolved and
approved. Nothing here generates a secret on Unraid.

```bash
# NOT-TO-EXECUTE: approved initial-install mutation template only.
set -euo pipefail
socket=____
initial_bundle=/mnt/cache/appdata/plainpost-sync-node/releases/____
initial_bundle_manifest_sha256=____
initial_api_oci_sha256=____
initial_node_oci_sha256=____
initial_import_mapping_sha256=____
release_bundle_pattern='^/mnt/cache/appdata/plainpost-sync-node/releases/[0-9a-f]{40}$'
sha256_pattern='^[0-9a-f]{64}$'
ssh_ro=(-o StrictHostKeyChecking=yes -o BatchMode=yes -o ClearAllForwardings=yes -o ForwardAgent=no -o RequestTTY=no -o ConnectTimeout=10)
scp_ro=(-o StrictHostKeyChecking=yes -o BatchMode=yes -o ClearAllForwardings=yes -o ForwardAgent=no -o ConnectTimeout=10)
[[ "$socket" != ____ && "$initial_bundle" =~ $release_bundle_pattern && "$initial_bundle_manifest_sha256" =~ $sha256_pattern && "$initial_api_oci_sha256" =~ $sha256_pattern && "$initial_node_oci_sha256" =~ $sha256_pattern && "$initial_import_mapping_sha256" =~ $sha256_pattern ]] || exit 64
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "install -d -o root -g root -m 0755 /mnt/cache/appdata/plainpost-sync-node /mnt/cache/appdata/plainpost-sync-node/releases /mnt/cache/appdata/plainpost-public; install -d -o root -g root -m 0700 /mnt/cache/appdata/plainpost-secrets; install -d -o 70 -g 70 -m 0700 /mnt/cache/appdata/plainpost-postgres; install -d -o 65532 -g 65532 -m 0700 /mnt/cache/appdata/plainpost-node /mnt/cache/appdata/plainpost-attachments /mnt/cache/appdata/plainpost-backups /mnt/cache/appdata/plainpost-receipts; test ! -e '$initial_bundle' && install -d -o root -g root -m 0755 '$initial_bundle'"
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -p -- ____/plainpost-api.oci.tar ____/plainpost-sync-node.oci.tar root@192.168.1.2:"$initial_bundle"/
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -pr -- ____/bundle/. root@192.168.1.2:"$initial_bundle"/
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "test -f '$initial_bundle/compose.unraid.yml' && test -f '$initial_bundle/env.unraid' && test -d '$initial_bundle/postgres/init' && test -f '$initial_bundle/SHA256SUMS' && test -f '$initial_bundle/image-import-mapping.txt' && test \"\$(sha256sum '$initial_bundle/SHA256SUMS' | cut -d ' ' -f 1)\" = '$initial_bundle_manifest_sha256' && test \"\$(sha256sum '$initial_bundle/image-import-mapping.txt' | cut -d ' ' -f 1)\" = '$initial_import_mapping_sha256' && cd '$initial_bundle' && sha256sum -c SHA256SUMS && test \"\$(sha256sum '$initial_bundle/plainpost-api.oci.tar' | cut -d ' ' -f 1)\" = '$initial_api_oci_sha256' && test \"\$(sha256sum '$initial_bundle/plainpost-sync-node.oci.tar' | cut -d ' ' -f 1)\" = '$initial_node_oci_sha256' && grep -Fx 'PLAINPOST_BUNDLE_ROOT=$initial_bundle' '$initial_bundle/env.unraid'"
# Run this docker load only after approved transport/import mapping and all bundle/archive checks prove the Compose refs.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker load -i '$initial_bundle/plainpost-api.oci.tar' && docker load -i '$initial_bundle/plainpost-sync-node.oci.tar'"
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -p -- ____/offline-secret-leaves/{postgres-superuser-password,postgres-server.key,central-db-password,node-db-password,backup-db-password,restore-admin-db-password,restore-stage-db-password} root@192.168.1.2:/mnt/cache/appdata/plainpost-secrets/
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -p -- ____/offline-secret-leaves/{central-database-url,central-rate-limit-pepper,central-notification-token-keyring,central-apns-signing-key.p8,central-tls.key,account-identity-pepper,account-pagination-keys.json,node-database-url,node-restore-admin-database-url,node-restore-stage-database-url,node-master-key,node-backup-key,node-tls.key,node-bootstrap-verifier.json,node-google-calendar-oauth-client-secret} root@192.168.1.2:/mnt/cache/appdata/plainpost-secrets/
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 'chown 70:70 /mnt/cache/appdata/plainpost-secrets/postgres-superuser-password /mnt/cache/appdata/plainpost-secrets/postgres-server.key /mnt/cache/appdata/plainpost-secrets/central-db-password /mnt/cache/appdata/plainpost-secrets/node-db-password /mnt/cache/appdata/plainpost-secrets/backup-db-password /mnt/cache/appdata/plainpost-secrets/restore-admin-db-password /mnt/cache/appdata/plainpost-secrets/restore-stage-db-password; chmod 0600 /mnt/cache/appdata/plainpost-secrets/postgres-superuser-password /mnt/cache/appdata/plainpost-secrets/postgres-server.key /mnt/cache/appdata/plainpost-secrets/central-db-password /mnt/cache/appdata/plainpost-secrets/node-db-password /mnt/cache/appdata/plainpost-secrets/backup-db-password /mnt/cache/appdata/plainpost-secrets/restore-admin-db-password /mnt/cache/appdata/plainpost-secrets/restore-stage-db-password; chown 65532:65532 /mnt/cache/appdata/plainpost-secrets/central-database-url /mnt/cache/appdata/plainpost-secrets/central-rate-limit-pepper /mnt/cache/appdata/plainpost-secrets/central-tls.key /mnt/cache/appdata/plainpost-secrets/account-identity-pepper /mnt/cache/appdata/plainpost-secrets/account-pagination-keys.json /mnt/cache/appdata/plainpost-secrets/node-database-url /mnt/cache/appdata/plainpost-secrets/node-restore-admin-database-url /mnt/cache/appdata/plainpost-secrets/node-restore-stage-database-url /mnt/cache/appdata/plainpost-secrets/node-master-key /mnt/cache/appdata/plainpost-secrets/node-backup-key /mnt/cache/appdata/plainpost-secrets/node-tls.key; chmod 0600 /mnt/cache/appdata/plainpost-secrets/central-database-url /mnt/cache/appdata/plainpost-secrets/central-rate-limit-pepper /mnt/cache/appdata/plainpost-secrets/central-tls.key /mnt/cache/appdata/plainpost-secrets/account-identity-pepper /mnt/cache/appdata/plainpost-secrets/account-pagination-keys.json /mnt/cache/appdata/plainpost-secrets/node-database-url /mnt/cache/appdata/plainpost-secrets/node-restore-admin-database-url /mnt/cache/appdata/plainpost-secrets/node-restore-stage-database-url /mnt/cache/appdata/plainpost-secrets/node-master-key /mnt/cache/appdata/plainpost-secrets/node-backup-key /mnt/cache/appdata/plainpost-secrets/node-tls.key'
# Public-leaf transfer uses the recorded table policies; Node certificate is the 65532:65532 mode-0600 exception.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 'chown 65532:65532 /mnt/cache/appdata/plainpost-secrets/central-notification-token-keyring /mnt/cache/appdata/plainpost-secrets/central-apns-signing-key.p8 /mnt/cache/appdata/plainpost-secrets/node-bootstrap-verifier.json /mnt/cache/appdata/plainpost-secrets/node-google-calendar-oauth-client-secret; chmod 0600 /mnt/cache/appdata/plainpost-secrets/central-notification-token-keyring /mnt/cache/appdata/plainpost-secrets/central-apns-signing-key.p8 /mnt/cache/appdata/plainpost-secrets/node-bootstrap-verifier.json /mnt/cache/appdata/plainpost-secrets/node-google-calendar-oauth-client-secret'
SSH_AUTH_SOCK="$socket" scp "${scp_ro[@]}" -p -- ____/offline-public-leaves/{postgres-ca.pem,postgres-server.crt,central-tls.crt,node-tls.crt,account-offline-root.pub,account-manifest.json} root@192.168.1.2:/mnt/cache/appdata/plainpost-public/
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 'chown 65532:65532 /mnt/cache/appdata/plainpost-public/node-tls.crt; chmod 0600 /mnt/cache/appdata/plainpost-public/node-tls.crt; chown root:root /mnt/cache/appdata/plainpost-public/postgres-ca.pem /mnt/cache/appdata/plainpost-public/postgres-server.crt /mnt/cache/appdata/plainpost-public/central-tls.crt /mnt/cache/appdata/plainpost-public/account-offline-root.pub /mnt/cache/appdata/plainpost-public/account-manifest.json; chmod 0444 /mnt/cache/appdata/plainpost-public/postgres-ca.pem /mnt/cache/appdata/plainpost-public/postgres-server.crt /mnt/cache/appdata/plainpost-public/central-tls.crt /mnt/cache/appdata/plainpost-public/account-offline-root.pub /mnt/cache/appdata/plainpost-public/account-manifest.json'
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker compose --project-name plainpost-sync-node --env-file '$initial_bundle/env.unraid' -f '$initial_bundle/compose.unraid.yml' up -d"

# NOT-TO-EXECUTE: initial-install rollback preserves data and stops only.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker compose --project-name plainpost-sync-node --env-file '$initial_bundle/env.unraid' -f '$initial_bundle/compose.unraid.yml' down"

# NOT-TO-EXECUTE: acceptance after approved startup.
SSH_AUTH_SOCK="$socket" ssh "${ssh_ro[@]}" root@192.168.1.2 "docker compose --project-name plainpost-sync-node --env-file '$initial_bundle/env.unraid' -f '$initial_bundle/compose.unraid.yml' ps"
```

`compose ps` is liveness/read-only probes only, not Task 6 acceptance.

The initial rollback does not erase data and does not assert restore. An upgrade
image rollback is allowed only when migration-compatible; after a forward-only
migration, do not claim image-only rollback is safe.

Once owner binding writes the bootstrap field, rollback is roll-forward only.
Recovery must preserve both databases, all application data, the exact local
profile and deployed verifier, and use a bootstrap-aware image. An older or
image-only release cannot read that installation state and is prohibited.

## Notification token key rotation

Notification migrations 0023 through 0030 are an unreleased, fresh-install
chain. Migration 0030 intentionally aborts if a database contains legacy
plaintext notification routes; it never guesses a key or silently backfills
plaintext. Resolve that pre-release state offline before installation.

Rotate the mode-0600 `central-notification-token-keyring` with a bounded overlap:

1. Add one new higher version while retaining the prior version; at most four
   `version:base64raw-32-byte-key` lines are accepted. Restart Central. New
   registrations use the highest version, while route resolution decrypts an
   older version and transactionally rewraps that exact row with the current key.
2. Query the Central database over the approved administrative path and verify
   `SELECT count(*) FROM notification_registrations WHERE apns_token_key_version = <prior-version>;`
   is zero. The count is operational evidence; never print token ciphertext,
   nonce, routing handle, account ID, device ID, or key material.
3. Do not remove the prior key version while that count is nonzero. Once it is
   zero, remove only that version, preserve the current version, restart Central,
   and verify notification registration and delivery health. Retain the previous
   encrypted database backup until the post-rotation checks pass.

## TLS certificate renewal

`central-tls.{crt,key}` and `node-tls.{crt,key}` are the host's Tailscale
Let's Encrypt certificate, valid for 90 days. Tailscale renews its own cached copy
under `/boot/config/plugins/tailscale/state/certs/`, but nothing copies that into
the Plainpost leaves. The 2026-07-15 certificate expired on 2026-10-13. After
that Cloudflare answered 502 to every request (`x509: certificate has expired`
in the `cloudflared` log), so every Apple sign-in failed, and both containers
showed as unhealthy.

[`renew-unraid-tls.sh`](../scripts/renew-unraid-tls.sh) fixes this. It is
installed as `/boot/config/plugins/plainpost-tls/renew-unraid-tls.sh`, and
`/boot/config/plugins/dynamix/plainpost-tls.cron` runs it daily at 04:17 (run
`update_cron` after editing; Unraid only merges cron files from `dynamix/` and
from installed plugins). It requests the certificate with `--min-validity 720h`.
When the served leaves differ, it writes through the existing files, which keeps
their owner, mode and bind-mounted inode, and keeps the old leaves as
`*.replaced-<UTC>`. Then it restarts Central, which loads its certificate only
at start. The Sync Node is not restarted: it re-reads its listener certificate
and key when either file changes, within about 10 seconds, and keeps serving the
old pair if the new one does not load (API-6). It logs to syslog as
`plainpost-tls`. Clients do not pin the key, so a new key is safe.

A Sync Node image built before that fix (main before 2026-11-16, commit
`d81033f7a`) loads its certificate once and must be restarted too. Until the Node
is upgraded, add `PLAINPOST_TLS_RESTART_NODE=yes` to the cron line, so the script
restarts both containers as it used to.

To check: `openssl x509 -in /mnt/cache/appdata/plainpost-public/central-tls.crt -noout -enddate`,
or run the script by hand. To confirm the running Node serves the renewed leaf:
`openssl s_client -connect <node address>:<port> -servername <host> </dev/null 2>/dev/null | openssl x509 -noout -enddate`. It prints `certificate current` when nothing changes.
Test it the way cron runs it, since crond's PATH lacks `/usr/local/sbin` where
`tailscale` lives:
`env -i HOME=/root PATH=/bin:/sbin:/usr/bin:/usr/sbin bash /boot/config/plugins/plainpost-tls/renew-unraid-tls.sh`.

Backup, restore, and data-restoring rollback remain unavailable until the
[backup/restore contract](backup-restore.md) integration handoff is complete.
The repaired Tailscale listener and Central-origin contracts are not blockers;
the remaining blocker is the in-process operations assembly and its release
acceptance. Do not execute any template without a new explicit approval.

## Outlook accounts

Not available in this bundle yet. The validated bundle has a closed set of Node variables and allows no
optional one, so it doesn't carry `PLAINPOST_NODE_MICROSOFT_OAUTH_CLIENT_ID`. Outlook accounts stay on
the device, and the app says your server hasn't set them up. `compose.yml` carries the variable: see
`microsoft-app-registration.md`.
