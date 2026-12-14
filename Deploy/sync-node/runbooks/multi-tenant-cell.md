# Multi-tenant cell

A cell is the set of Node processes that share one PostgreSQL database, one
object store and one OpenBao, and serve many tenants
(`PLAINPOST_NODE_TENANCY=multi`). Cells that move tenants between them share
that OpenBao cluster and Transit mount ("Moving a tenant"). In production a multi-tenant Node requires:

- `PLAINPOST_NODE_KEY_PROVIDER=openbao`
- `PLAINPOST_NODE_GMAIL_OAUTH=off`
- `PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT=off`: the server keeps a body
  search index only for a mail account whose user opted in. Turning an
  account's index off rebuilds its rows headers-only, but the old body terms
  stay in dead tuples, WAL and backups until VACUUM and the 30-day backup
  retention age them out, and in the planner statistics of
  `node_messages.search_document` until the next ANALYZE
- `PLAINPOST_NODE_TENANT_KEY_DESTROYER=external`
- the tenant admin listener: `PLAINPOST_NODE_TENANT_ADMIN_ADDR` and its three
  `PLAINPOST_NODE_TENANT_ADMIN_TLS_*` files
- the cell listener: `PLAINPOST_NODE_CELL_ADDR` and its three
  `PLAINPOST_NODE_CELL_TLS_*` files
- `PLAINPOST_NODE_CELL_ADVERTISE_URL`
- `PLAINPOST_NODE_CLIENT_PUBLIC_URL`, the cell's own HTTPS name with its
  client TLS files

The process refuses to start without any of them.

`PLAINPOST_NODE_TRUSTED_EDGE_CIDRS` is required too, also for a multi Node
with no edge in front of it: set it to a loopback /32 (for example
`127.0.0.1/32`) so no forwarded header from the open network is trusted. Broad
and IPv4-mapped prefixes are refused.

## Process lifecycle

These hold for every Node process, single or multi mode, under any
orchestrator.

**Stop grace.** Give the container at least **120 s** between SIGTERM and
SIGKILL (`stop_grace_period: 120s` in Compose,
`terminationGracePeriodSeconds: 120` in Kubernetes). Docker's default is 10 s
and Kubernetes' 30 s; either cuts sends under way at every rollout, leaving
them "may have been sent".

**SIGTERM / SIGINT.** The first signal starts the graceful shutdown, bounded by
90 s in all:

1. Client admission closes and the scheduler stops claiming jobs, so nothing
   due during the drain starts a send.
2. The HTTP listeners drain, for at most 20 s.
3. Running scheduled jobs and detached mutation runs finish, for at most 60 s;
   a job that has not started goes back unpenalised and runs on the next
   start.
4. Calendar workers stop and the runtime stops.

Steps 3 and 4 run even when step 2 timed out on a slow client; the process then
exits non-zero without closing the stores under the handler still running. A
second SIGTERM or SIGINT during the drain ends the process at once (the log
says so after the first, `node_shutdown_started`); it is for an operator at a
terminal, never for an orchestrator.

**Crash recovery.** A scheduled job's lease is renewed every 40 s while it runs
and lasts 2 min, so after a crash (SIGKILL, OOM, host loss, exit 70) another
process, or the restarted one, reclaims the job within about 2 minutes. A send
that had begun is settled from its journal, never sent twice.

**Exit codes.** The restart policy must restart on every non-zero exit.

| Code | Meaning |
|---|---|
| 0 | stopped by a signal, cleanly |
| 1 | a startup or runtime failure, or a shutdown that did not drain in time; the log names the stage |
| 70 | (multi mode, EX_SOFTWARE) a tenant runtime outlived its lease; the process exits rather than risk two holders |
| 75 | (EX_TEMPFAIL) the key provider's data key expired (OpenBao unreachable past the cache bound) or was destroyed; the next process waits for the key |

**Endpoints.**

- `GET /healthz` (client listener; the image's `/plainpost-sync-node healthcheck`
  probes it): liveness. It fails only after 10 min of continuous,
  restart-repairable startup failure, when the in-process watchdog also exits.
  Use it as the liveness probe.
- `GET /readyz` (client and admin listeners): readiness, fail-closed until
  migrations, keys and activation are ready; the admin listener's adds detail.
  Use it as the readiness probe and to gate traffic during a rollout.
- `GET /metrics` (metrics listener, private network only): Prometheus metrics,
  tenant-free in multi mode (see "Metrics").

## Metrics

Besides the process, Go runtime and pool metrics, every label set below is
closed and names no tenant.

| Metric | Mode | Meaning |
|---|---|---|
| `plainpost_node_http_requests_total{listener,code_class}` | both | requests answered, by listener (`client`, `admin`, `metrics`, `other`) and status class (`2xx` …) |
| `plainpost_node_scheduled_job_runs_total{kind,outcome}` | both | job runs this process recorded: `completed`, `retried`, `deferred`, `failed`, `released`, `lease_lost`; sum across processes |
| `plainpost_node_scheduled_jobs_in_progress{kind}` | both | job runs in progress in this process |
| `plainpost_node_key_arenas`, `…_unlocked`, `…_refused_total` | both | tenant key memory: arenas mapped, not locked, refused in production |
| `plainpost_node_attachment_work_in_flight`, `…_limit`, `…_refusals_total` | both | attachment opens and hydrations holding a slot, the limit, refusals (`attachment busy`) |
| `plainpost_node_scheduled_jobs{state,kind}` | both | jobs by state (`scheduled`, `running`, `failed`) and kind |
| `plainpost_node_scheduled_jobs_stuck_running` | both | running jobs whose lease ended more than 5 min ago |
| `plainpost_node_sync_mailboxes{state}` | both | active mailboxes: `current`, `retrying`, `blocked`, and `baseline_incomplete` (overlapping the others) |
| `plainpost_node_notification_outbox_pending` | both | notification envelopes waiting for the relay |
| `plainpost_node_operational_state_read_failed` | both | 1 when the last read of the four gauges above failed |

These five gauges are read from the database: in single mode the
installation's rows, at most every 15 s; in multi mode every tenant of the cell,
summed by the `plainpost_cell_operational_counts` database function (a SECURITY
DEFINER aggregate that returns counts only), at most once a minute. Every
process of a cell reports the same cell-wide values, so aggregate them with
`max` rather than `sum`. In multi mode `sync_mailboxes` carries no error tags
(the readiness detail of single mode still does).

Alert on `scheduled_job_runs_total{outcome="failed"}` rising,
`scheduled_jobs_stuck_running > 0`, `sync_mailboxes{state="blocked"} > 0`, a
growing outbox, `code_class="5xx"` rising, `key_arenas_unlocked > 0` and
`attachment_work_refusals_total` rising.

## Rotating a tenant's Transit key

Rotating a tenant's Transit key (`POST transit/keys/plainpost-tenant-<id>/rotate`)
does not rewrap the data key stored in `node_tenant_keys`. After a rotation run

```bash
plainpost-sync-node operations tenant-key rewrap --tenant <tenant-id>
```

for each rotated tenant (single mode: without `--tenant`). It re-encrypts the same
data keys (the current one and, during a data key rotation, the previous one)
under the latest version, so nothing is resealed and the Node keeps running.
Raise the key's `min_decryption_version` only after every row was rewrapped; a
row left under a retired version stops opening. The Node's token needs
`transit/encrypt/plainpost-tenant-*` for this (both Node policies grant it from
this release; reload the policy on an existing OpenBao).

Rotating the Transit key protects the wrapped copies of the data key. It does
not replace the data key: anyone who already holds it (a memory read, a
break-glass unwrap) still reads every row sealed under it.

## Rotating a tenant's data key

After a suspected data key exposure, replace the key itself:

```bash
plainpost-sync-node operations tenant-key rotate --tenant <tenant-id>
```

(single mode: without `--tenant`). It works as the Node's runtime database role
and its OpenBao token, so run it in a Node container (hosted, on any cell Node:
`docker compose -p sync-node --env-file sync-node.env --env-file image.env exec
sync-node /plainpost-sync-node operations tenant-key rotate --tenant <tenant-id>`);
`tenant-key rewrap` runs the same way.
Every Node process of the cell must already run a release with migration 0104
(key versions): an older process cannot open a rotated key. The Node keeps
serving throughout. The command:

1. has Transit generate a fresh data key, stored as the next version beside the
   replaced one (`node_tenant_keys.key_version`, `previous_wrapped_key`);
2. rewraps every one of the tenant's secrets under it (the secret store's
   rotation). From here a process still holding only the replaced key refuses
   the tenant's secret work for a moment: its key check sees the new version
   within about a minute and restarts the tenant (multi mode, on its tenure) or
   the process (single mode, exit 75);
3. waits until 6 minutes have passed since the rotation, the longest a process
   may keep sealing new content under the replaced key;
4. reseals every content row under the new key (the content backfill);
5. retires the replaced key once nothing is sealed under it.

Each step can be stopped and run again: a second `rotate` finds the rotation
under way (the replaced key still kept) and finishes it, without making a third
key. If content rows cannot be resealed (a row that does not open), the command
stops before step 5 and keeps the replaced key (single mode: `operations status`
counts the rows as pending). Output names no tenant.

Rotating the data key does not touch backups: a backup taken before the
rotation still holds content sealed under the replaced key and the wrapped
copy of it, which the Transit key still opens. To make those unreadable too,
expire the backups taken before the rotation.

## Admin client CA

The tenant admin listener admits any client certificate that chains to
`PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CA_FILE` and carries the clientAuth
extended key usage. There is no further authorisation: every such certificate
has full admin rights, including create, pause, erase and export of any
tenant. That CA must issue only to Sync Control, and nothing else may hold a
certificate from it.

Set `PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CRL_FILE` to a PEM CRL file to make
revocation work: the listener re-reads it on every handshake and request, and
refuses a leaf it lists. It fails closed: a missing, malformed or out-of-date
file, or one not signed by the leaf's own issuer, refuses every admin client
(only the admin plane stops). Every certificate in the client CA file is a trust
anchor, so to be able to retire an intermediate, list that intermediate there
and not its root.

## One object store per cell

Give each cell its own object store: its own filesystem root
(`PLAINPOST_NODE_ATTACHMENT_DIR`) or its own S3 prefix. Tenant moves and erase
purges act on a tenant's namespace inside the cell's store. When two cells
share a store, an import into one finds the other's objects and refuses, and
an erase purge can delete objects the other cell still serves.

## The cell certificate

One certificate serves two roles: the cell listener's server certificate, and
the client certificate the proxy transport presents to other processes. It
needs both serverAuth and clientAuth extended key usage, and a subject
alternative name that matches the host of `PLAINPOST_NODE_CELL_ADVERTISE_URL`,
because a proxying process verifies the holder's name against that URL. The
certificate and `PLAINPOST_NODE_CELL_TLS_CLIENT_CA_FILE` come from one CA that
is trusted by every process of the cell and by nothing else; the transport
trusts only that CA, never the system roots.

## Enable the cell listener cell-wide in one step

A process with the cell listener and a process without it cannot proxy to each
other: one sends mutual TLS to a listener that the other does not serve, and
the other sends plain requests to a client listener. Roll the listener out to
every process of the cell in the same change, not one process at a time.
Production refuses to start without it.

## Finding a tenant by its origin

Every per-tenant admin route takes the tenant ID, which the Node generates at
create. When Sync Control knows only the origin, it finds the tenant with
`GET /admin/v1/tenants?origin=<canonical origin>` (the origin URL-encoded, the
only query parameter). The answer is the same `node-admin.tenant.v1` as
`GET /admin/v1/tenants/{id}`, an erasing tenant's with its `erase`, or 404 when
the origin holds no tenant (a purged tenant's origin included). The wire is in
`node-admin-wire.md`.

## A lost 201 on tenant create

Creating a tenant returns 201 with the new tenant and its genesis bootstrap,
which exists only in that response. If Sync Control loses the response, a
second create for the same origin is refused as `tenant_exists`. Do not retry
the create. Recover in this order:

1. Look the tenant up by origin: `GET /admin/v1/tenants?origin=…`. Read its
   `id`.
2. Erase it: `POST /admin/v1/tenants/{id}/erase`. With the external destroyer,
   confirm the key as in "Erasing a tenant with the external destroyer" below.
3. Wait until `GET /admin/v1/tenants/{id}` answers `lifecycle` `erased` (its
   `erase.phase` is `purged`). The origin is free from then on.
4. Create the origin again.

## A create that failed and rolled back

A create that fails after writing the tenant (OpenBao or the database failing
part-way) answers 503 and rolls the tenant back through an erase: the tenant
is erasing with a receipt, under an ID Sync Control never received. Until the
erase saga purges it, the origin is held and a retried create answers 409
`tenant_exists`. With the Node's own destroyer the saga finishes alone. With
the external destroyer, which production requires, it stops at
`provider_drained` until the key is confirmed:

1. Look the tenant up by origin: `GET /admin/v1/tenants?origin=…`. It answers
   `lifecycle` `erasing` with an `erase`. Read its `id`.
2. Poll `GET /admin/v1/tenants/{id}` until `erase.phase` is
   `provider_drained`.
3. Delete the Transit key `plainpost-tenant-<id>` and confirm it with
   `POST /admin/v1/tenants/{id}/key-destroyed`, as below. A rolled-back create
   may never have made the key; deleting a key that does not exist is still a
   confirmation.
4. Once the tenant reads `erased`, create the origin again.

## Erasing a tenant with the external destroyer

With `PLAINPOST_NODE_TENANT_KEY_DESTROYER=external` the Node never deletes a
tenant's Transit key; Sync Control's destroyer does, and confirms it. The
erase still needs the key until it reaches `provider_drained`: it returns the
tenant's snoozed mail to the inbox, saves its pending scheduled sends as
drafts and revokes its Calendar grant, and all three read sealed data. A key
deleted earlier leaves snoozed mail hidden and pending sends lost for good.

1. Poll `GET /admin/v1/tenants/{id}` until `erase.phase` is
   `provider_drained`. Never delete the key before.
2. Delete the Transit key `plainpost-tenant-<id>` on the cell's Transit mount
   (`PLAINPOST_NODE_OPENBAO_TRANSIT_MOUNT`).
3. Confirm with `POST /admin/v1/tenants/{id}/key-destroyed`
   (`{"kind":"node-admin.key-destroyed.v1"}`). Before `provider_drained` the
   Node answers 409 `tenant_not_erasing` and records nothing; that refusal
   guards only the confirmation, not the deletion, so step 1 is the
   destroyer's to keep.

The saga then counts the key destroyed once the Transit key is gone, and
purges the tenant. `erase.keyDestroyedAt` appears from then on.

## Erasing a whole cell

A multi-tenant Node has no installation-wide erase (`POST /v1/operations/erase`
and `operations erase` refuse in multi mode). To retire a cell and erase
everything in it:

1. Stop creating and importing tenants in the cell at Sync Control.
2. Move away every tenant that stays a customer ("Moving a tenant" below).
3. Erase every other tenant through the admin API
   (`POST /admin/v1/tenants/{id}/erase`), confirming each key as above, until
   each reads `lifecycle` `erased`. Do not skip this for a tenant: its erase is
   what returns its snoozed mail, saves its pending sends and revokes its
   Calendar grant at the provider.
4. Stop every Node process of the cell.
5. Delete the cell's PostgreSQL database, its object store (filesystem root or
   S3 prefix), its backups, and its certificates. Delete the cell's Transit
   keys only if no other cell uses that Transit mount for a moved tenant.

## Monitoring the overdue-erase gauge

`plainpost_node_tenant_erase_overdue{stage="key"|"purge"}` is a count for the
whole cell, and every process exports the same value. Aggregate it with `max`
across processes, never `sum`, or the alert fires at N times the real count.

## Monitoring the held-tenant gauge

`plainpost_node_tenant_runtimes_held` is the number of tenant runtime leases
one process holds after its last lease round. It has no label of its own; the
scrape's `instance` names the process. Unlike the erase gauge, `sum` it across
processes for the cell's held total. Compare the per-process values to see the
skew.

## How tenants rebalance

A process that holds clearly more than its fair share hands tenants over, so a
process that restarted gets its share back without waiting for a lease to
expire. The fair share is `ceil(tenants / live holders)`. Every process checks
in on each lease round (`node_tenant_runtime_holders`), so a process holding
nothing still counts, and a process that died drops out one lease TTL (30 s)
after its last round. A process that shuts down cleanly checks out at once.

Only a process that can run what it receives counts. A process whose key service
does not answer (OpenBao down, a bad token or policy), or whose activation failed
in the last minute, is still failing or has been stuck for 30 s, checks in as not
ready. It does not count in anyone's share, and it sheds nothing itself. While
another process is ready it makes no fair-share claims either, so it gains nothing
from what others shed; it still renews what it holds and takes a tenant a device
waits for on it. With no ready process it claims as usual, so a false alarm cannot
leave tenants unserved. It also takes a tenant it saw free in three balance reads
in a row, the same tenant, which no other process is taking (an older binary's
smaller share during a rollout can leave some), and claims as usual once three balance reads in a row
have failed. A device waiting on it can make it take a tenant in the middle of a
hand-over, by design: the device is there now. The answer is at most a round old. So during an OpenBao
outage tenants stay where they run on their cached keys. A tenant that cannot
activate (a corrupt key) keeps its process from receiving for as long as it stays
held there; the cell is then less balanced, not less available.

A process starts shedding above its share + `max(2, 10% of the share)` and goes
on until it holds no more than its share. It starts at most one hand-over per
round interval (10 s), with one in flight, and only once the last tenant it gave
away has another holder. If nobody takes that tenant within two round intervals,
shedding pauses for two minutes. It skips a tenant that started in the last
minute, has jobs due, has a request other than a held delta in flight for 2 s or
more, is erasing, or is failing, restarting or backing off. A process alone in
the cell never sheds, and the skew can stay inside that tolerance.

A hand-over never cuts work. It skips a tenant with a detached send, a running job
or calendar work in progress (an invitation being submitted). It then drains while nothing irreversible has happened: for up to 10 s the
tenant answers 503 with `Retry-After: 1` and takes on no new runs, jobs or calendar work, and
waits for what is running. If that does not end in time it gives up: the runtime
was never touched, what was running finishes normally, and requests flow again. The
tenant then stays out of the choice for 15 minutes, doubling per failure up to six
hours; other hand-overs go on.

Once drained, the tenant takes the planned stop, and only then is the lease
released. It keeps answering 503 until the next process claims it: within a round
interval, or sooner if a device asks another process for it. The process that shed
it leaves it alone for two round intervals (30 s if its release failed), then may
take it back if nobody did.

A peer that crashes counts until its check-in expires, up to 30 s. In that time
a process sheds at most one tenant, because nobody takes it and shedding pauses;
that tenant is back after at most about 20 s.

## Moving a tenant

A move keeps the tenant ID. The tenant's Transit key name depends on the ID
alone (`plainpost-tenant-<id>`), and the archive carries the tenant's wrapped
data key, its Calendar grant and its mailbox state. The destination therefore
depends on the same Transit key, the same Calendar grant and the same provider
mailboxes as the source. Move in this order:

1. Begin the move at the source
   (`POST /admin/v1/tenants/{id}/move/begin`, empty body). This sets the move's
   hold: no runtime takes the tenant, its holder stops its node and lets it
   go, and its row no longer changes. Nothing syncs, no scheduled send or
   snooze return runs, and its clients are answered "unavailable" (the apps
   show Plainpost Sync as unreachable and keep the mail they hold). A pause,
   resume, suspend, limits, erase or erase schedule for it is refused with
   409 `tenant_moving` until the move ends; Sync Control tries again by
   itself. The tenant keeps the lifecycle it had (active, paused or
   suspended) through the move.
   Repeat `GET /admin/v1/tenants/{id}/move` until it answers `"moving":true`
   and `"running":false`: the holder lets go within one lease term. A
   suspension alone is not enough and no longer needed: a suspended tenant
   keeps syncing and serving, and what it wrote after its export never
   reached the destination.
2. Export it at the source (`operations tenant-export`, or
   `POST /admin/v1/tenants/{id}/export`). A tenant without the hold, or one a
   runtime still runs, is not exported (409 `tenant_not_moving`,
   `tenant_still_running`). A tenant with an erase schedule in
   force (`erase_schedule.v1`) is not held or exported (409 `erase_schedule_exists`):
   schedules are directory rows and do not travel with the archive. Clear it
   first (`DELETE /admin/v1/tenants/{id}/erase-schedule`) and, once the move
   is done, set it again at the destination under a **new** schedule ID with
   the same `erasesAt`. Cancelled and consumed schedule IDs stay at the
   source; IDs are unique UUIDs, so none can collide at the destination.
   No schedule can be set while the tenant is held. Calling the move off
   (step 5's `move/end`, at the source) while the export streams stops it:
   the archive is cut short and import refuses it.
3. Import it at the destination (`operations tenant-import`, or
   `POST /admin/v1/tenants/import`). Record the import receipt it answers
   (`import receipt: <hex>` on stdout; the `Plainpost-Import-Receipt` response
   header): step 6 needs it. The destination must reach the same
   OpenBao cluster and the same Transit mount as the source. An import into a
   cell with another OpenBao or mount succeeds, but the tenant can never
   activate there: its data key cannot be unwrapped.
4. Verify the tenant at the destination: `GET /admin/v1/tenants/{id}` there
   answers it with the same `genesisComplete` as the source's (a tenant that
   finished genesis reads true in both cells, so its data key unwraps under
   the shared Transit key). A source that never finished genesis reads false
   in both cells: then verify instead that the import succeeded and the GET
   answers 200.
5. Point the tenant's DNS name and Sync Control at the destination, then end
   the move there (`POST /admin/v1/tenants/{id}/move/end`). An imported
   tenant arrives under the hold, so the destination runs nothing until
   then, and the source runs nothing either: the two cells never run the
   tenant at once. It has the lifecycle and dates it had at the source.
   To call a move off instead, end it at the source and delete the
   destination's copy (`tenant-remove-moved` there, with the archive as
   `--restore-archive`).
6. Remove the source copy with `operations tenant-remove-moved` (below), giving
   it the receipt step 3 printed. Keep the archive until this has run.

The archive keeps the tenant's search index and its per-mailbox search
markers (`node_search_applied`) as the source had them. The destination's
search Rebuilder reconciles them against the destination's own
`PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT` and the tenant's stored settings:
a tenant with no stored choice moves from a cell whose default is on to one
whose default is off (or the reverse) and is rebuilt there. Until a mailbox is
reconciled, search reports `bodySearched: false` for it rather than claiming
its bodies were searched.

Never erase the source copy, through `POST …/erase` or any other way. An erase
works on what the destination now uses: it moves every message in
`Plainpost/Snoozed` back to the inbox (the destination's live snoozes too),
saves the pending sends to Drafts (which the destination then also sends),
revokes the shared Calendar grant at Google, and destroys the shared Transit
key. The destination's sealed bodies, drafts, secrets and attachments become
unreadable for good.

### Removing the source copy

`operations tenant-remove-moved` deletes the tenant's attachment namespace
and every row it owns from this cell. It runs as the migrator
(`PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE` is required), with the cell's
configuration, on a process of the source cell:

```bash
set -euo pipefail
: "${TENANT_ID:?ID of the tenant moved away from this cell}"
: "${TENANT_ORIGIN:?the tenant's canonical origin, https://<host>:<port>, as the move recorded it}"
: "${IMPORT_RECEIPT:?the receipt the destination's tenant-import printed}"
/plainpost-sync-node operations tenant-remove-moved --tenant "$TENANT_ID" --origin "$TENANT_ORIGIN" --import-receipt "$IMPORT_RECEIPT"
```

The receipt is the safeguard: only a committed import prints it, and the command
compares it with what an export of this cell's copy would give now (tenant,
origin, lifecycle, schema version, every table's row count and row digest,
object count).
Without a match it refuses and changes nothing: "the confirmation does not match
this cell's copy". The cause is that the copy changed after its export: the
move was ended here and begun again, or rows were written by hand. Do not work
around that: the destination does not hold those changes. Compare the two cells,
then export again and repeat the move.

The source cannot reach the destination, so this is not a live check. It does not
show the destination still holds the tenant today, which is why step 4 verifies
it there first. An operator can compute the receipt by hand from the archive, so
it stops mistakes, not a determined operator. The receipt covers every table's
rows (a SHA-256 of each table as exported), so a row edited in place fails it
as a row added or removed does. A re-run of a removal that stopped part-way (the tenant reads
`erasing`) still takes the argument but does not compare it: the first run did,
and the objects may be partly gone.

If the receipt is lost, the import's outcome was unknown, or the owner decides
the source's differences do not matter, read the tenant at the destination (step
4) and use `--restore-archive "$ARCHIVE"` instead of `--import-receipt`, naming
the complete archive. The command reads all of it and refuses one of another
tenant, origin or schema version, and one cut short. That mode shows only that the
archive exists, so record who decided and why. Restoring a tenant in place also
uses it: replacing a damaged copy means its import can only come after the removal.

It refuses while an erase schedule is in force on the source ("an erase
schedule is in force on the source; cancel it first"): the delete would drop
the schedule row and the destination has none, so a later scheduled erase
there would read as the user cancelling. Cancel it
(`DELETE /admin/v1/tenants/{id}/erase-schedule`), set a new one at the
destination, then run the command again.

`--origin` is required and must equal the tenant's recorded origin exactly
(copy it from the export's `GET /admin/v1/tenants/{id}`). On a mismatch the
command refuses and changes nothing, so a mistyped tenant ID does not remove
another tenant.

While a source is being removed, `GET /admin/v1/tenants/{id}` answers
`lifecycle` `erasing` with no `erase` member. That state means a moved source
is being removed: never erase it. `POST /admin/v1/tenants/{id}/erase` on it
answers 409 `tenant_erasing`. A tenant stuck there (after "a runtime still
holds the tenant" that nobody re-ran) is finished by running
`tenant-remove-moved` again. A tenant that is erasing with an `erase` member
belongs to the erase saga.

It writes no erase receipt, so the ID can be imported back later. It runs no
provider drain and never touches the Transit key. It refuses a tenant that is
not held for a move ("the tenant is not being moved"), one a runtime still
runs, and one with an erase receipt (the erase saga owns it). It
marks the tenant erasing, and waits up to two
minutes for any lease to lapse. If a runtime still holds the tenant then, it
fails before deleting anything (the tenant stays erasing, so no runtime
claims it again): run it again. A run that stopped part-way resumes
the same way, and a tenant already removed reports that nothing was removed.

## The export and import commands

`operations tenant-export` and `operations tenant-import` move a tenant
between cells (above) and restore one. They run as the migrator
(`PLAINPOST_NODE_MIGRATION_DATABASE_URL_FILE` is required) and use the same
configuration as the cell:

```bash
set -euo pipefail
: "${TENANT_ID:?tenant ID to export}"
: "${ARCHIVE:?absolute path of a new archive file}"
/plainpost-sync-node operations tenant-export --tenant "$TENANT_ID" --out "$ARCHIVE"
```

In production the migrator is the role `plainpost_node_migrator` on the
database `plainpost_sync_node`: BYPASSRLS, owner of that database only, no role
memberships, `search_path=public`. `operations migrate`, `tenant-export`,
`tenant-import` and `tenant-remove-moved` must run as that role; `serve`
refuses it and runs as the runtime role `plainpost_sync_node`.

The output file must not exist; it is removed again when the export fails.
Import the archive on a process of the destination cell, whose object store is
its own and holds nothing for the tenant, and whose OpenBao Transit mount is
the source's:

```bash
set -euo pipefail
: "${ARCHIVE:?absolute path of the archive to import}"
/plainpost-sync-node operations tenant-import --in "$ARCHIVE"
```

It prints the import receipt that `tenant-remove-moved` asks for at the source. An import refuses a tenant whose ID or origin already exists in the cell, one
whose attachment namespace already holds objects, an archive of another schema
version, and one larger than `PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES`. A failure
reporting that the outcome is unknown means the commit may have happened: read
the tenant before retrying. An archive is sealed under a key that only the
tenant's own Transit key unwraps (`node-admin.tenant-archive.v2`): both cells
must reach that key, a changed or cut archive does not import, and once the
tenant is erased no copy opens. Archives still hold the tenant's data; keep
them on private storage and delete them once the source copy is removed.
