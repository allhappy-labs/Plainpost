# Sync Node erase

Erase removes only Node-managed state. It never deletes provider-hosted mail,
the provider account, Central records, or external immutable copies.

```bash
set -euo pipefail
: "${STACK_DIR:?absolute directory containing compose.unraid.yml}"
: "${ENV_FILE:?absolute non-secret environment file}"
COMPOSE=(docker compose --project-name plainpost-sync-node --env-file "$ENV_FILE" -f "$STACK_DIR/compose.unraid.yml")
[[ "$STACK_DIR" = /* && "$ENV_FILE" = /* ]]
test -d "$STACK_DIR"; test -f "$STACK_DIR/compose.unraid.yml"
```

## Native authenticated erase

The native client authenticates locally and requires the exact phrase
`ERASE SYNC NODE` before calling `POST /v1/operations/erase`. The Node derives
the account from the authenticated session; no path, key, provider credential,
or raw error is accepted from the client.
Only an admin device may erase; a member device gets `403 unauthorized`.

## Offline local operator erase

Stop and drain the Node, then invoke the image's actual `/plainpost-sync-node`
entrypoint. The command is interactive and the confirmation is exact.

```bash
set -euo pipefail
"${COMPOSE[@]}" stop sync-node
restart_node() { "${COMPOSE[@]}" start sync-node; }
trap restart_node EXIT
# The image entrypoint prompts for a fresh phrase from /dev/tty. Do not pass
# the phrase as an argument or through piped stdin.
"${COMPOSE[@]}" run --rm --no-deps --entrypoint /plainpost-sync-node sync-node \
  operations erase
"${COMPOSE[@]}" start sync-node
"${COMPOSE[@]}" exec -T sync-node /plainpost-sync-node healthcheck
trap - EXIT
```

If the command reports `operator_action_required`, inspect and delete every
operator-controlled copy of the account backup, copied backup key, and
immutable snapshot or object version. The Node cannot detect those copies from
the receipt path. After verifying deletion, record a fresh, local attestation
against the latest backup identity; the prompt requires this exact phrase and
must be entered on an interactive terminal:

```bash
"${COMPOSE[@]}" run --rm --no-deps --entrypoint /plainpost-sync-node sync-node \
  operations attest-external-copies
```

The attestation is durable and path-free. It is invalidated by every new
backup, export, or copy declaration, and it is only valid for the current
account and latest backup revision. Rerun `operations erase` after recording
it. The Node acknowledges its own erase, so the rerun ends `erased`; it needs
no Central. An unknown or unavailable obligation is never treated
as cleared.

The journaled saga records stop, attachment purge, database purge, secret
purge, managed backup purge, receipt publication, and the Node's own
acknowledgement.
The inner erase journal, outer cleanup checkpoint, and encrypted cleanup-only
recovery envelope live in the private Node data directory outside the mail
database. They are retained until the terminal acknowledgement is durable, so
a database drop or crash is resumed safely on restart.
It also purges the current and all historical generated restore resources before
acknowledgement. Rerun the same command after a crash; never delete its journal
or receipt. `erased` is terminal local success. `operator_action_required`
means external copies remain and must be handled separately.

## Multi-tenant Nodes

A multi-tenant Node (`PLAINPOST_NODE_TENANCY=multi`) has no account-wide erase:
the commands above refuse to run there. A tenant is erased through the tenant
admin API, which Sync Control calls over mutual TLS. The erase stops the
tenant, drains it at the provider, destroys its key through the external
destroyer, and then purges its data. The external destroyer deletes the key
only once the erase reads `erase.phase` `provider_drained`: see "Erasing a
tenant with the external destroyer" in `multi-tenant-cell.md`. An erase that
is overdue shows in the cell-wide `plainpost_node_tenant_erase_overdue` gauge.
A whole cell is never erased by one command; it is erased only by "Erasing a
whole cell" in `multi-tenant-cell.md`, which also covers the rest of running a
cell. A tenant moved to another cell is never erased at the source: see
"Moving a tenant" there.

## After an erase

An erased Node stays erased: it refuses to start, so its old account can never
come back. To set the server up again, stop the stack, delete the Node's data
directory and its PostgreSQL volume, start it, and run the setup again with a
new Server Setup file.

Status and logs are intentionally limited to phase/category/timestamp data;
paths, IDs, keys, credentials, provider mail, and raw errors must not appear.
