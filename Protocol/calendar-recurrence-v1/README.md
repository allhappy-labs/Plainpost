# calendar-recurrence-v1

Recurrence expansion in the calendar engine (`core/calendar/ical`), pinned from Go (Spec A phase 7, P7-v1).
Go only: the Swift apps expand no recurrence (they show the `recurring` flag the core sends).

- `fixtures/project-v1.json`: `ical.Project` over one iCalendar resource and a window. `input.calendar` is the
  resource's content lines inside `BEGIN:VCALENDAR`/`VERSION`/`PRODID` … `END:VCALENDAR` (the reader joins them
  with CRLF); `input.window` is `{start, end, timeZone}` (RFC 3339 instants and the view zone). `expect` is the
  events in the projection's order (`uid`, the canonical `recurrenceID`, `title`, `start`/`end` as node-calendar-v1
  CalendarTimes, `recurring`), or `{count, head, tail}` (the first and last three) for more than 40 events, or
  `{error}`: any refusal fails the whole resource.
- `fixtures/expand-v1.json`: `ical.ExpandRecurrence`, which Google's projection runs on an event's recurrence lines:
  an exact start and end instant in `timeZone` (the instant decides a fold's side), `dateOnly`, the `RRULE`/`RDATE`/
  `EXDATE` lines and a window → the occurrences as RFC 3339 in `timeZone`, the same summary, or `{error}`.

Areas: FREQ × INTERVAL × COUNT/UNTIL (UTC, local, date, on timed, all-day and floating series), BYDAY ordinals,
negative BYMONTHDAY, BYSETPOS, BYWEEKNO, BYYEARDAY, WKST, EXDATE/RDATE (zones, lists, PERIOD), RECURRENCE-ID
overrides (moved in and out of the window, cancelled, orphaned, duplicate, THISANDFUTURE refused), DST gaps and folds
in the series zone (Europe/Berlin, America/New_York, Australia/Lord_Howe, America/Santiago), all-day series in the
view zone, floating series, VTIMEZONE vs IANA zones and unresolved TZIDs, Outlook/Exchange VTIMEZONEs whose observances
start in 1601 (CAL-2), BYDAY ordinals past their period's bounds in an event or VTIMEZONE rule (refused before
rrule-go, which panicked on them: CAL-1), the window bounds (31 days in the view zone,
exclusive ends), the 10,000-event cap and the expansion step budget.

Capture: `PLAINPOST_VECTOR_CAPTURE=1 go test ./core/calendar/ical -run TestCaptureCalendarRecurrence` rewrites both
files from the case lists in `core/calendar/ical/vector_recurrence_test.go`. A case pending on Go keeps the intended
`expect` written in that list. Readers: `TestVectorCalendarRecurrenceProject`, `TestVectorCalendarRecurrenceExpand`.
