# calendar-ical-v1

The iCalendar and iTIP identity and edit paths of the calendar engine (`core/calendar/ical`, `core/calendar/delivery`),
pinned from Go (Spec A phase 7, P7-v2). Go only: the Swift apps parse and write no iCalendar (they read the
`method` parameter of a `text/calendar` MIME part, nothing inside it).

Calendars in inputs are content lines (the reader joins them with CRLF and a final CRLF). An emitted calendar is its
physical lines with folding kept, or `{count, head, sha256}` above 160 lines; a VTIMEZONE of more than 24 lines (one
derived from the IANA database spans twelve years of transitions) is written as its first 14 lines, one
`(… N more lines, sha256 <hex>)` line over the whole block and `END:VTIMEZONE`. A DTSTAMP the code takes from the wall
clock (a REPLY, an edit) is written `DTSTAMP:(now)`, and a mail's Date header `Date: (now)`. Errors are codes: the
calendar sentinels as `invalid`, `conflict` and `not_found`, everything else its own snake_case text.

- `fixtures/decode-v1.json`: `Decode`'s limits and refusals (2 MiB, 64 KiB unfolded lines, depth 64, 2,000
  components, parameters on BEGIN/END, unbalanced or trailing content), then the preserving encoder over the tree:
  sorted properties and parameters, RFC 6868 parameter escapes, 75-octet folding at UTF-8 boundaries, TEXT escapes,
  vendor properties and components kept; `UID` and the named properties' text values.
- `fixtures/invitations-v1.json`: `ParseInvitations` (one row per VEVENT; the semantic revision ignores property
  order and includes METHOD and VTIMEZONEs) and `InvitationDetails` (title, location, times, meeting URL).
- `fixtures/reconcile-v1.json`: `ReconcileInvitation` for REQUEST (newer by SEQUENCE then DTSTAMP, RSVP and
  PARTSTAT, occurrences materialized from the master, VTIMEZONE replacement and collisions), CANCEL (series,
  stored and generated occurrences), REPLY and REFRESH (refused).
- `fixtures/identity-v1.json`: `ResourceIdentities`, `OccurrenceRecurrenceID`, `calendar.RecurrenceKey`, a new
  event's identities (`calendar.CreateSeed` → Google event id, CalDAV UID and resource name) and
  `SameWrittenIntent`.
- `fixtures/documents-v1.json`: the iTIP REPLY (`Reply`, `ReplyForInvitation`), attendee copies (`AttendeeCopy`,
  `AttendeeOccurrenceCopy`), organizer edits (`ApplyEdit`, `InspectEdit`) and new events (`BuildCreatedEvent` with
  `calendar.RepeatRule`'s presets, `ReadCreatedEventDetails`).
- `fixtures/delivery-v1.json`: `PrepareInvite`, `PrepareReply`, `PrepareUpdate` and `InspectResponse` with the RFC 6047
  entity `calendarMIME` freezes (headers with folded To: and RFC 2047 Subject:, 7bit or base64 with 76-character
  lines, the decoded body).

Capture: `PLAINPOST_VECTOR_CAPTURE=1 go test ./core/calendar/ical ./core/calendar/delivery -run
'TestCaptureCalendarICal'` rewrites the files from the case lists in `core/calendar/ical/vector_ical_test.go` and
`core/calendar/delivery/vector_ical_test.go`. A case pending on Go keeps the intended `expect` written in its list.
Readers: `TestVectorCalendarICalDecode`, `…Invitations`, `…Reconcile`, `…Identity`, `…Documents` (`ical`) and
`TestVectorCalendarICalDelivery` (`delivery`). The derived VTIMEZONE digests follow the host's zone database for
Europe/Berlin (2025–2037).
