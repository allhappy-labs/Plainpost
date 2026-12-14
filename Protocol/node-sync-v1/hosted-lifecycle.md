# Hosted tenant lifecycle

A hosted tenant is `active`, `paused`, `suspended` or `erasing` (reported to
devices as `suspended`). A self-hosted Node never leaves `active` and has no
`hosted.v1` capability. `suspended` does everything `paused` does; only the
reason differs.

| While `paused` or `suspended` | What happens |
| --- | --- |
| Reads, search, `GET /v1/account/data-export`, `POST /v1/scheduled-jobs/read` | Served |
| `schedule_job`, `update_scheduled_job` | `503 unavailable`, reason `hosted_paused` or `hosted_suspended`; nothing recorded |
| `cancel_scheduled_job`, every mail mutation, immediate send | Served |
| Mail sync | Continues |
| Scheduled jobs | None claimed |
| Snoozed threads | Returned to the Inbox at the pause; a resume does not snooze them again |
| Rules | Do not run on new mail, and new mail is not evaluated later; existing-mail requests wait for a resume |

## A lifecycle that can't be read

`GET /v1/status` still answers, with `"hosted":{"state":"unknown"}`. The Node is
hosted and says nothing else: devices keep what they last read. `hosted` left out
means a Node that isn't hosted, so it never stands for a failed read. A scheduling
operation is refused with `503 unavailable` and no reason.

## Resume

Moving to `active` fails every `scheduled_send` already due, in the same
transaction, with `lastError` exactly:

    Plainpost Sync was paused.

It is never sent by itself. Devices treat it as not sent. A push follows
within about 30 seconds, and the draft's follow-up reminders end with it. A send
due later keeps its time. A send the Node had already begun keeps the outcome
its journal records, and is never submitted twice. A send claimed but not begun
fails like any other. Follow-ups and snooze
returns due during the pause run after the resume.

Repeating a pause or a resume changes nothing.

## The directory window

Processes cache a tenant's record for 2 seconds, and the process serving the
admin request forgets it at once. So another process can still claim a job for
2 seconds after a pause. A scheduled send stops at its own begin, which reads the
tenant in its transaction. Other job kinds can run. The same window applies to the
scheduling refusal.

## Erase

The dates in `hosted` (`pausesAt`, `erasesAt`) are display only. The Node never
erases by itself: Sync Control holds the clock. A device cannot cancel a lapse
erase.
