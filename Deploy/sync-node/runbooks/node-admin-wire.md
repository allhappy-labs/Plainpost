# Tenant admin wire (`node-admin.*`)

The tenant admin API is Sync Control's interface to a multi-tenant Node
(`PLAINPOST_NODE_TENANCY=multi`). It listens on
`PLAINPOST_NODE_TENANT_ADMIN_ADDR`, over TLS 1.3 only, to clients whose
certificate chains to `PLAINPOST_NODE_TENANT_ADMIN_TLS_CLIENT_CA_FILE`
(see "Admin client CA" in `multi-tenant-cell.md`). The code is
`Services/PlainpostGo/internal/node/tenantadmin`.

## Encoding

- JSON bodies are canonical: sorted keys, no whitespace. Times are UTC to the
  second, `YYYY-MM-DDTHH:MM:SSZ`. The one exception is `bootstrap` in
  `node-admin.tenant-created.v1`: the v3 Server Setup file's own bytes, in its
  frozen key order, which Sync Control passes through unchanged.
- A JSON request is one object of at most 4096 bytes. Each member name must
  match exactly, at most once, with no `null` value. Unknown members, trailing
  data and other kinds are refused with 400 `invalid_request`.
- Responses never carry mail content, provider identities or account IDs.
- Every response is `Cache-Control: no-store`.

## Problems

Every refusal is `{"code":"<code>","kind":"node-admin.problem.v1"}`. The codes
form a closed set:

| Code | Status | Meaning |
| --- | --- | --- |
| `invalid_request` | 400 | The request is malformed: body, kind, members, origin, query, archive or archive size. |
| `not_found` | 404 | No such route, an unknown tenant ID, the installation tenant, or an origin no tenant holds. |
| `tenant_exists` | 409 | The origin (create, import) or ID (import) is already in the cell, or the tenant's attachment namespace already holds objects (import). |
| `tenant_erasing` | 409 | The tenant is erasing or erased (purged). Erasing is terminal. For an import, the ID was erased; its receipt is its tombstone. For `POST …/erase`, the tenant is erasing with no erase receipt: a moved source being removed (see below). |
| `tenant_not_erasing` | 409 | A key-destroyed confirmation for a tenant with no erase receipt, or one whose erase has not reached `provider_drained`. |
| `erase_schedule_cancelled` | 409 | A set of an erase schedule ID that was cancelled (a retry never revives it), or an erase with an `eraseScheduleID` that is cancelled, replaced or missing. |
| `limits_above_cell` | 409 | A tenant's limits set a field above the cell's own configured value, every tenant's ceiling. |
| `erase_schedule_exists` | 409 | A set of an erase schedule while another ID is scheduled, or under an ID another tenant's schedule holds; a tenant export while a schedule is in force. |
| `tenant_moving` | 409 | The tenant is held for its move to another cell: a pause, resume, suspend, limits, erase or erase schedule changes nothing now. Not final: retry after the move, as for `unavailable`. |
| `tenant_not_moving` | 409 | An export of a tenant that is not held for a move. |
| `tenant_still_running` | 409 | An export of a held tenant whose runtime has not stopped yet. Retry: the holder lets go within one lease term. |
| `unavailable` | 503 | The Node cannot answer now. Every route answers it until the process's startup checks pass. Retry. |

## The tenant: `node-admin.tenant.v1`

| Member | Presence | Value |
| --- | --- | --- |
| `createdAt` | absent once the directory row is gone (below) | time |
| `erase` | once an erase was requested | the erase object, below |
| `erasesAt` | when scheduled | time |
| `genesisComplete` | always | `true` once the tenant's installation state is active (so its data key unwraps) |
| `id` | always | tenant ID, lower-case UUID |
| `kind` | always | `node-admin.tenant.v1` |
| `lifecycle` | always | `active`, `paused`, `suspended`, `erasing` or `erased` |
| `origin` | absent once the directory row is gone (below) | canonical origin, `https://<host>:<port>` |
| `pausesAt` | when scheduled | time |

A tenant whose directory row is gone answers from its erase receipt alone,
with `erase`, `genesisComplete` `false`, `id`, `kind` and `lifecycle`, and
neither `origin` nor `createdAt`. The erase saga deletes the row during the
purge, at phase `key_destroyed`, so this shape is `lifecycle` `erasing` with
`erase.phase` `key_destroyed` until the purge is marked, then `lifecycle`
`erased` with `erase.phase` `purged`. Lookup by origin answers 404
`not_found` from the row's deletion on.

The erase object:

| Member | Presence | Value |
| --- | --- | --- |
| `keyDestroyedAt` | from phase `key_destroyed` on | time |
| `phase` | always | `requested`, `workers_stopped`, `provider_drained`, `key_destroyed` or `purged` |
| `purgedAt` | at phase `purged` | time |
| `report` | always | `calendarFailed`, `calendarRevoked`, `sendsFailed`, `sendsSaved`, `snoozesFailed`, `snoozesReturned`: counts |
| `requestedAt` | always | time |

`keyDestroyedAt` is the signal for the erase confirmation copy: while it is
absent, "Finishing up: returning snoozed mail to your inbox."; once present,
"Your messages are deleted now. Backup copies are deleted within 30 days."

## Routes

Every route answers 503 `unavailable` until the startup checks pass. Any
other path or method is 404 `not_found`. `{id}` is a lower-case tenant ID;
any other form is 404.

### `POST /admin/v1/tenants`: create

- Request: `{"kind":"node-admin.tenant-create.v1","origin":"<canonical origin>"}`.
  The origin is `https://` plus `tenant.CanonicalOrigin` of its host, a public
  name with an explicit port.
- 201: `{"bootstrap":<v3 Server Setup file>,"kind":"node-admin.tenant-created.v1","tenant":<node-admin.tenant.v1>}`.
  The genesis bootstrap exists only in this response.
- 400 `invalid_request`; 409 `tenant_exists` (the origin is held); 503
  `unavailable` (a failure after the row rolls the tenant back through an
  erase; see "A create that failed and rolled back" in `multi-tenant-cell.md`).

### `GET /admin/v1/tenants?origin=<canonical origin>`: find by origin

- Query: exactly one parameter, `origin`, once, URL-encoded, checked as create
  checks it.
- 200: `node-admin.tenant.v1`, the same as `GET /admin/v1/tenants/{id}`.
- 400 `invalid_request` (a missing, repeated or extra parameter, or an origin
  that is not canonical); 404 `not_found` (no tenant holds the origin, a purged
  one included); 503 `unavailable`.

### `GET /admin/v1/tenants/{id}`: read

- 200: `node-admin.tenant.v1` as the directory holds it now, an erased
  tenant's included.
- 404 `not_found` (unknown, or the installation tenant); 503 `unavailable`.

### `POST /admin/v1/tenants/{id}/pause`, `/resume`, `/suspend`: lifecycle

- Request: `{"erasesAt"?:time,"kind":"node-admin.lifecycle-request.v1","pausesAt"?:time,"unlessSuspended"?:"true"}`.
  With `unlessSuspended`, a tenant suspended by then changes in no way, and the
  answer says `suspended`: a lapse never lifts an operator's suspension.
  The tenant moves to `paused`, `active` or `suspended` from any of the three,
  and both scheduled dates become the request's (an absent one is cleared).
- Pausing or suspending from active records `paused_at`; a repeat keeps it.
  Resuming from either fails every scheduled send already due with
  `last_error` "Plainpost Sync was paused.", in the flip's own transaction, so
  a send due during a pause is never sent by itself. Its push follows from the
  tenant's lifecycle worker. A repeated resume changes nothing. A send already
  begun (journalled) keeps its journal's outcome. A send still in the future
  keeps its time. A paused tenant's snoozed threads return to the Inbox, and its
  rules and follow-up checks stop until it resumes; resume re-snoozes nothing.
- 200: `node-admin.tenant.v1`.
- 400 `invalid_request`; 404 `not_found` (unknown, or the installation
  tenant); 409 `tenant_erasing` (erasing or erased); 503 `unavailable`.

### `POST /admin/v1/tenants/{id}/notice`: warn of an erase

- Request: `{"id":"<1-128 of A-Za-z0-9._->","kind":"node-admin.notice-request.v1","notice":"erase_in_7_days"|"erase_in_1_day"}`.
- 204: one push event per account (kind `service_notice`). Repeating an `id`
  records nothing more.
- 400 `invalid_request`; 404 `not_found`; 409 `tenant_erasing`; 503 `unavailable`.

### `PUT /admin/v1/tenants/{id}/limits`: set the tenant's own limits

- Request: `{"kind":"node-admin.tenant-limits.v1","limits":{…}}`. `limits` holds
  any of `dailyDownloadMB` (100-1000000), `mailboxes` (1-200),
  `recipientsPerMessage` (1-256) and `scheduledSendsPerDay` (1-100000), whole
  numbers; an absent member is the cell's configured value
  (`PLAINPOST_NODE_TENANT_DAILY_DOWNLOAD_BUDGET_MB`, `…_MAILBOXES_PER_TENANT`,
  `…_RECIPIENTS_PER_MESSAGE`, `…_SCHEDULED_SENDS_PER_DAY`), and `{}` clears the
  tenant's own limits. Central derives them from the plan of the tenant's
  billing subject; the Node never hears the plan.
- 204: stored in place of any earlier limits (`node_tenants.limits`). The
  tenant's node reads them within 5 s, with no restart; the mailbox cap reads
  them in the transaction that adds an account. The cell's value stays the
  ceiling where it reads them too, so a cell lowered later still holds.
- 400 `invalid_request`; 404 `not_found` (unknown, or the installation tenant);
  409 `limits_above_cell` (a member above the cell's value); 409
  `tenant_erasing` (erasing or erased); 503 `unavailable`.

### `POST /admin/v1/tenants/{id}/erase`: request the erase

- Request: `{"kind":"node-admin.erase-request.v1"}`, or
  `{"eraseScheduleID":"<uuid>","kind":"node-admin.erase-request.v1"}` for the
  erase a schedule is due for (see the erase schedule below).
- 202: `node-admin.tenant.v1` with its `erase`. A repeat answers the first
  receipt, an erased tenant's included.
- With `eraseScheduleID`, the erase happens only if that schedule is in
  force, decided in the erase's own transaction. A `scheduled` schedule
  becomes `consumed` and the erase is requested. An already `consumed` one
  answers the existing receipt. A cancelled, replaced or missing schedule is
  409 `erase_schedule_cancelled` and nothing is written. The Node does not
  check the due time: Sync Control owns it. The consumed schedule outlives
  the purge, so a retry after the purge answers 202 with the receipt
  (lifecycle `erased`).
- 400 `invalid_request` (`eraseScheduleID` must be a lowercase UUID); 404
  `not_found` (unknown, or the installation tenant); 409 `tenant_erasing`
  (the tenant is `erasing` with no `erase`: see below); 409
  `erase_schedule_cancelled`; 503 `unavailable`.

A tenant that reads `lifecycle` `erasing` with no `erase` member is a moved
source whose copy `operations tenant-remove-moved` is removing (or a removal
that stopped and awaits a re-run). Its key and mailboxes belong to the
destination, so it is never erased: this route answers 409 `tenant_erasing`
and writes no receipt. Do not read the state as a lost erase request. The
operator re-runs `tenant-remove-moved`, after which the tenant is gone.

### `POST /admin/v1/tenants/{id}/key-destroyed`: confirm the key

- Request: `{"kind":"node-admin.key-destroyed.v1"}`. Send it only after the
  external destroyer deleted the Transit key, and delete the key only once
  `erase.phase` is `provider_drained`.
- 202: `node-admin.tenant.v1`, the tenant as it stands. The Node only records
  the confirmation: the answer is usually still `erase.phase`
  `provider_drained`. The Node's erase saga moves the erase to `key_destroyed`
  later, once it has the confirmation and sees the Transit key gone. A repeat
  is accepted, at `provider_drained`, `key_destroyed` or `purged`, and
  answers the tenant as it stands then.
- 400 `invalid_request`; 409 `tenant_not_erasing` (an erase still at
  `requested` or `workers_stopped`, or no erase receipt: an unknown tenant
  ID answers this too, never 404); 503 `unavailable`.

### The erase schedule: `/admin/v1/tenants/{id}/erase-schedule`

A scheduled erase (`erase_schedule.v1`) is a pending erase date set without
changing the tenant's lifecycle. Every member device sees it in
`/v1/status`, and any of them can cancel it with
`POST /v1/account/erase-schedule/cancel` (the device wire is
`Protocol/node-sync-v1/erase-schedule.md`). The Node never erases on its own:
Sync Control erases at the due time with `POST …/erase` and
`eraseScheduleID`, and the Node refuses a schedule that is no longer in force.
It is unrelated to the lifecycle routes' `erasesAt`, which a pause, resume or
suspend rewrites.

The schedule: `node-admin.erase-schedule.v1`:

```json
{"cancelledAt"?:time,"erasesAt":time,"id":"<uuid>","kind":"node-admin.erase-schedule.v1","reason":"start_over","requestedAt":time,"state":"scheduled"|"cancelled"|"consumed"}
```

`cancelledAt` appears only on a `cancelled` schedule. `requestedAt` is when
the Node stored it. Every schedule ID is kept for good, one row per ID: a
cancelled ID is never revived, even after a later ID replaced it and was
cancelled in turn. A tenant has at most one schedule in force (`scheduled`)
at a time; a new start-over uses a new ID. The purge deletes the tenant's
schedules except the consumed one, which outlives it with the erase receipt.
A tenant with a schedule in force is not exported (see the export below).

#### `POST /admin/v1/tenants/{id}/erase-schedule`: set

- Request: `{"erasesAt":time,"id":"<uuid>","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
  every member required. `id` is a lowercase UUID chosen by Sync Control
  (not the nil UUID). `erasesAt` must be after the Node's now and at most 90
  days ahead. Anything else is 400 `invalid_request`.
- 201: the new schedule, `state` `scheduled`.
- 200: the same `id` is already `scheduled` (a retry): the stored schedule,
  whose `erasesAt` wins.
- 409 `erase_schedule_cancelled`: that `id` was cancelled (whatever was set
  since). A retried request never revives it; a new start-over uses a new
  `id`.
- 409 `erase_schedule_exists`: another `id` is `scheduled`, or the `id` is
  another tenant's.
- 409 `tenant_erasing`: the tenant is erasing or erased, or that `id` was
  consumed.
- 404 `not_found`: unknown, or the installation tenant. 503 `unavailable`.

#### `GET /admin/v1/tenants/{id}/erase-schedule`: read

- 200: the schedule in force, else the latest set, in any state. 404
  `not_found`: the tenant has none (an unknown tenant included). After a
  purge it reads the consumed schedule. 503 `unavailable`.

#### `DELETE /admin/v1/tenants/{id}/erase-schedule`: clear

- No body (400 `invalid_request` with one). The operator cancels the
  schedule in force.
- 200: the schedule it cancelled, `state` `cancelled`. 404 `not_found`: none is
  `scheduled` (none set, already cancelled, or its erase began). 503
  `unavailable`.

Any other method on the route is 404 `not_found`.

### `GET /admin/v1/erasures?phase=<phase>`: list erases by phase

- Query: exactly one `phase` parameter, once, holding one of `requested`,
  `workers_stopped`, `provider_drained`, `key_destroyed`, `purged`. Anything
  else is 400 `invalid_request`.
- 200: `{"erasures":[{"id":"<tenant id>","phase":"<phase>","requestedAt":"<time>"}],"kind":"node-admin.erasures.v1"}`.
  Oldest request first (ties by ID), at most 1000 entries; an empty list is
  `"erasures":[]`. Entries carry no content, origin or report.
- Sync Control reads `provider_drained` to find erases awaiting its key
  destruction (then confirms with `key-destroyed`), and `purged` to confirm
  a tenant is gone: the receipt outlives the tenant's rows.
- 400 `invalid_request`; 503 `unavailable`.

### The move hold: `/admin/v1/tenants/{id}/move`

A tenant moves to another cell under a hold (see "Moving a tenant" in
`multi-tenant-cell.md`). While it is set no runtime takes the tenant and its
holder lets it go, its clients are answered unavailable, and its row does not
change.

- `POST …/move/begin` (empty body) sets the hold; a tenant already held stays
  so. `POST …/move/end` (empty body) clears it; a tenant not held stays so.
  `GET …/move` reads it.
- 200: `node-admin.tenant-move.v1`,
  `{"kind","moving","movingSince"?,"running"}`. `moving`: the hold is set
  (`movingSince`, when). `running`: a runtime still holds the tenant; an
  export and the source's removal wait for `moving` true and `running` false.
- 400 `invalid_request` (a body); 404 `not_found` (unknown, or the
  installation tenant); 409 `tenant_erasing` (begin of an erasing or erased
  tenant); 409 `erase_schedule_exists` (begin while an erase schedule is in
  force: it would not travel); 503 `unavailable`.

### `POST /admin/v1/tenants/{id}/export`: export

- Request: an empty body.
- 200 `application/vnd.plainpost.tenant-archive`: the tenant archive
  (`node-admin.tenant-archive.v2`), streamed: a tar sealed in chunks with
  AES-256-GCM under a random archive key wrapped by the tenant's own Transit
  key, so only a cell reaching that key opens it, a changed, cut or extended
  archive does not import, and the tenant's erase makes every copy
  unreadable. A failure once the archive has started aborts the connection,
  so the client sees a truncated archive, which an import refuses.
- 400 `invalid_request` (a body); 404 `not_found` (unknown, or the
  installation tenant); 409 `tenant_erasing` (erasing or erased); 409
  `tenant_not_moving` (begin the move first); 409 `tenant_still_running`
  (its runtime has not stopped yet; retry); 409
  `erase_schedule_exists` (an erase schedule is in force: the archive would
  not carry it; clear it and set a new one at the destination, see "Moving a
  tenant" in `multi-tenant-cell.md`); 503 `unavailable`.

### `POST /admin/v1/tenants/import`: import

- Request: `Content-Type: application/vnd.plainpost.tenant-archive`, a tenant
  archive (v2; a v1 bare tar is refused), at most
  `PLAINPOST_NODE_TENANT_IMPORT_MAX_BYTES`. The cell must reach the tenant's
  Transit key (the same OpenBao).
- 201: `node-admin.tenant.v1`, the imported tenant under its archived ID,
  origin, lifecycle and dates. It arrives under the move's hold: nothing runs
  it until `POST …/move/end`. The archive's manifest carries a SHA-256 of
  each table's rows, checked as the rows are read. The `Plainpost-Import-Receipt` response header
  holds the receipt `operations tenant-remove-moved` asks for at the source
  (lowercase hex).
- 400 `invalid_request` (another content type, a malformed or tampered
  archive, one whose key does not unwrap, another schema version, rows of
  another tenant, or over the limit); 409 `tenant_exists`; 409
  `tenant_erasing` (an erased ID, or a tenant whose Transit key is
  destroyed); 503 `unavailable` (Transit unreachable, or an outcome the Node
  could not read back: read the tenant before retrying).
