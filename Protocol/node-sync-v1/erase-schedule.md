# Scheduled erase (`erase_schedule.v1`)

A hosted Node (`PLAINPOST_NODE_TENANCY=multi`) can hold a **scheduled erase** for a tenant: a
pending erase date that the operator (Sync Control) sets without changing the tenant's
lifecycle. It exists for the owner's start-over: a person who lost every device asks for their
account to be erased in 7 days. Until then any member device that still exists sees the date in
`/v1/status` and can cancel it.

The Node is the authority on cancellation. **The Node never erases on its own**, and it does
not check the due time. The operator decides when to erase, and the Node erases only if the
schedule is still in force at that moment. A compromised control plane can therefore schedule
only a visible, cancellable erase.

The capability is listed in `/v1/capabilities` only in multi mode, as `hosted.v1` is. A
self-hosted Node has no tenant admin listener, so it can never hold a schedule. It does not
list `erase_schedule.v1`, and the cancel route below answers 404.

## States

Each schedule has an ID chosen by the operator (a UUID, lowercase), a `reason` (always
`start_over`), an erase time (`erasesAt`) and a state. Every ID is kept for good, and a tenant
has at most one schedule in force at a time:

| State | Meaning |
| --- | --- |
| `scheduled` | In force. Devices see it in status; the operator may erase with its ID. |
| `cancelled` | A member device or the operator cancelled it. It is kept, so a retried set of the same ID is refused instead of reviving it, even after later IDs. |
| `consumed` | The operator's erase with its ID began. It can no longer be cancelled. |

A new start-over uses a new ID. While one is `scheduled`, a set under another ID is refused.
Purging the tenant removes its schedules except the consumed one, which outlives it with the
erase receipt.

A tenant export (a cell move) does not carry schedules, so a tenant with one in force is not
exported. The operator clears it, moves the tenant, and sets a new ID at the destination.

## Device wire

### `GET /v1/status`: the `hosted` member

The `hosted` member gains two members, present together or not at all, only while a schedule is
`scheduled` and the tenant is not erasing:

| Member | Content |
| --- | --- |
| `eraseScheduleReason` | `start_over`. |
| `eraseScheduledAt` | The erase time, `YYYY-MM-DDTHH:MM:SSZ`. |

Keys stay in byte order: `eraseScheduleReason`, `eraseScheduledAt`, `erasesAt`, `pausesAt`,
`state`. For example:

```json
{"eraseScheduleReason":"start_over","eraseScheduledAt":"2026-11-04T10:00:00Z","state":"active"}
```

`erasesAt` is a separate, unrelated lifecycle date (a lapse, P2) and is unchanged. A strict
reader refuses one schedule member without the other, and any other reason.

Status reads the tenant's directory record, which each Node process caches for its directory
TTL. A schedule that is set or cancelled shows at once on the process that made the change.
Other processes show it within the TTL.

### `POST /v1/account/erase-schedule/cancel`

- Ordinary signed-session admission: only an authenticated member device of the account reaches
  it, and the session middleware refuses removed and unknown devices. Node-account trust has no
  device roles, so **any** member device may cancel.
- `Content-Type: application/json`, no query, and the body is exactly
  `{"kind":"node-account.erase-schedule-cancel-request.v1"}` (no whitespace, no other member).
- `200 application/json`, `Cache-Control: no-store`:

```json
{"kind":"node-account.erase-schedule-cancel-result.v1","state":"cancelled"}
```

  `state` is `cancelled` when a schedule was in force and is now cancelled, or `none` when
  nothing was scheduled. A second device's tap after the first one's cancel is harmless and
  answers `none`.
- The Node forgets its cached directory entry for the tenant, so this device's next status
  shows no schedule.
- The Node logs nothing at Info or above.
- Problems are `node-sync.problem.v1`:

| Status | Category | Reason | When |
| --- | --- | --- | --- |
| 409 | `conflict` | `erase_underway` | The erase began (the schedule was consumed, or the tenant is already erasing). It can't be stopped. |
| 403 | `unauthorized` | | No authenticated member device (no session principal). |
| 405 | `invalid_request` | | Not `POST` (`Allow: POST`). |
| 400 | `invalid_request` | | A query, or any body other than the exact request. |
| 415 | `invalid_request` | | `Content-Type` is not exactly `application/json`. |
| 404 | `invalid_request` | | A self-hosted Node: the route does not exist. |
| 503 | `unavailable` | | The Node can't answer now. Retry. |

## Operator wire

The tenant admin listener (mutual TLS, multi mode only) sets, reads and clears schedules, and
erases on the precondition that a schedule is in force. The full wire, bodies and codes are in
`Deploy/sync-node/runbooks/node-admin-wire.md`:

- `POST /admin/v1/tenants/{id}/erase-schedule` sets a schedule, `GET` reads it, and `DELETE`
  cancels it as the operator.
- `POST /admin/v1/tenants/{id}/erase` with `eraseScheduleID` erases only if that schedule is
  in force.

## The precondition

The operator's erase with `eraseScheduleID` decides cancellation inside the erase's own
database transaction. That transaction locks the tenant row and then the schedule row:

- The schedule with that ID is `scheduled`: it becomes `consumed`, and the erase is requested
  in the same transaction.
- It is already `consumed`: the existing erase receipt is answered (a retry).
- Anything else (cancelled, replaced by another ID, or no schedule at all) is refused with
  `409 erase_schedule_cancelled`, and nothing is written.

A device's cancel takes the same locks, so a cancel and an erase that race have exactly one
winner. Either the cancel answers `cancelled` and the erase is refused with nothing erased, or
the erase answers `202` and the cancel answers `409 erase_underway`. Never both, never neither.

The consumed schedule outlives the purge, so a retried scheduled erase of a purged tenant
answers its receipt (`202`, lifecycle `erased`).
