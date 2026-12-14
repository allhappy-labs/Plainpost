"""calendar-draft-v1 cases: what the event editor's draft may be saved as (Swift capture, phase 7 plan P7-v3).

Swift's `CalendarEventDraft.wireCreate(zoomLink:calendars:)` (its `validation`, then the wire create; since P7-t1 the core's) twinned the Sync
Node's create admission (`core/calendar.ValidateCreate`, the guest cap of `CreateService`). The input is core-api-v1's
`ValidateCalendarDraft` request without its `kind`; the expect is its `ValidateCalendarDraftResult` without its
`kind`: the wire create, or the first problem in Swift's order. A draft Swift accepts must make a create the Node
admits. Go reads it in core/calendar/admission (`ValidateDraft`, TestVectorCalendarDraft, P7-v3 Go half), which also
checks every expected create against `core/calendar.ValidateCreate`. Since P7-t1 the apps validate through the core
(`ValidateCalendarDraft`), and the Swift reader (PlainpostCoreBridgeTests' CalendarDraftVectorTests) runs every case
through it.
"""
from datetime import datetime, timedelta, timezone

FAMILY = "calendar-draft-v1"


def ms(text):
    """Unix milliseconds of an RFC 3339 time with an explicit offset (no tz database involved)."""
    stamp = datetime.fromisoformat(text.replace("Z", "+00:00"))
    return (stamp - datetime(1970, 1, 1, tzinfo=timezone.utc)) // timedelta(milliseconds=1)


NOW = ms("2026-03-09T08:00:00Z")  # the host clock the request carries; no rule reads it today


WORK = {
    "id": "cal-work",
    "name": "Work",
    "color": "#3366ff",
    "timezone": "Europe/Berlin",
    "writable": True,
    "scheduling": True,
    "meet": False,
}


def calendar(**overrides):
    value = dict(WORK)
    value.update(overrides)
    return value


def draft(start="2026-03-10T09:00:00+01:00", end="2026-03-10T10:00:00+01:00", **overrides):
    """A Tuesday-morning hour in Berlin on the writable Work calendar; overrides replace members (None drops one)."""
    base = {
        "title": "Design review",
        "guests": [],
        "location": "",
        "notes": "",
        "startInstant": ms(start),
        "endInstant": ms(end),
        "allDay": False,
        "timeZone": "Europe/Berlin",
        "repeat": "none",
        "meeting": "none",
        "calendarID": "cal-work",
        "calendar": calendar(),
    }
    for key, value in overrides.items():
        if value is None:
            base.pop(key, None)
        else:
            base[key] = value
    return base


def all_day(start, end, **overrides):
    return draft(start=start, end=end, allDay=True, **overrides)


def problem(code, field=None, guest=None):
    value = {"code": code}
    if field is not None:
        value["field"] = field
    if guest is not None:
        value["guest"] = guest
    return {"problem": value}


cases = []


def c(id, doc, d, pending=None, expect=None):
    case = {"id": id, "doc": doc, "input": {"draft": d, "now": NOW}, }
    if pending:
        case["pending"] = pending
    if expect is not None:
        case["expect"] = expect
    cases.append(case)


def guests(count, domain="example.com"):
    return [f"guest{index:03d}@{domain}" for index in range(count)]


# The plain create.
c("timed-plain", "An hour on a writable calendar: the create names its instants with the zone's offset.", draft())
c("timed-utc-zone", "UTC writes Z.", draft(start="2026-03-10T08:00:00Z", end="2026-03-10T09:00:00Z", timeZone="UTC"))
c("timed-etc-gmt-plus-5", "Etc/GMT+5 is five hours behind UTC.", draft(timeZone="Etc/GMT+5"))
c("timed-half-hour-zone", "A half-hour zone keeps its minutes.", draft(timeZone="Asia/Kolkata"))

# Title.
c("title-trimmed", "The title is sent trimmed.", draft(title="  Design review \n"))
c("title-empty", "No title.", draft(title=""))
c("title-blank", "Spaces, tabs and newlines only.", draft(title=" \t\r\n "))
c("title-no-break-space", "A no-break space is whitespace.", draft(title=" "))
c("title-zero-width-space", "Foundation trims U+200B too: no title.", draft(title="​"))
c("title-1024-scalars", "1024 code points is the limit.", draft(title="a" * 1024))
c("title-1025-scalars", "1025 is too long.", draft(title="a" * 1025))
c("title-1024-astral", "Astral code points count once each.", draft(title="\U0001F600" * 1024))
c("title-1025-astral", "1025 astral code points are too long.", draft(title="\U0001F600" * 1025))
c("title-1025-before-trim", "The limit applies after trimming.", draft(title=" " + "a" * 1024))
c("title-tab-inside", "A tab inside the title is a control character.", draft(title="Design\treview"))
c("title-newline-inside", "So is a line break.", draft(title="Design\nreview"))
c("title-delete", "DEL is a control character.", draft(title="Design\u007freview"))
c("title-c1-control", "A C1 control inside the title.", draft(title="Design\u0085review"))
c("title-emoji-zwj", "A joined emoji (ZWJ, a format character) is text, not a control character.", draft(title="Family \U0001F468‍\U0001F469‍\U0001F467 dinner"))
c("title-direction-mark", "A right-to-left mark is a format character the Node takes.", draft(title="שלום ‏(HE)"))
c("title-byte-order-mark-inside", "U+FEFF inside a title is a format character.", draft(title="Design﻿review"))

# Location.
c("location-trimmed", "The location is sent trimmed.", draft(location="  Room 4  "))
c("location-trailing-newline", "A trailing newline is trimmed before the control check.", draft(location="Room 4\n"))
c("location-newline-inside", "A line break inside the location.", draft(location="Room 4\nFloor 2"))
c("location-4096", "4096 code points is the limit.", draft(location="x" * 4096))
c("location-4097", "4097 is too long.", draft(location="x" * 4097))
c("location-4096-padded", "The limit applies to what is sent, after trimming.", draft(location="x" * 4096 + "  "))

# Notes.
c("notes-kept-verbatim", "Notes keep their whitespace, line breaks and tabs.", draft(notes="  Agenda:\n- one\r\n\t- two  "))
c("notes-16000", "16000 code points is the limit.", draft(notes="n" * 16000))
c("notes-16001", "16001 is too long.", draft(notes="n" * 16001))
c("notes-control", "A control character other than a line break or tab.", draft(notes="Agenda\u0001"))
c("notes-delete", "DEL in the notes.", draft(notes="Agenda\u007f"))
c("notes-vertical-tab", "A vertical tab is not a line break.", draft(notes="Agenda\u000bnext"))

# Order of the text checks.
c("order-title-first", "A missing title wins over everything else.", draft(title=" ", location="x" * 5000, calendarID=""))
c("order-lengths-before-controls", "Lengths are checked before control characters.", draft(title="Design\u0001", notes="n" * 16001))
c("order-text-before-calendar", "Text problems come before the calendar.", draft(location="a\nb", calendarID=""))

# Calendar.
c("calendar-none-chosen", "No calendar chosen.", draft(calendarID=""))
c("calendar-not-offered", "The chosen calendar isn't the one offered.", draft(calendarID="cal-other"))
c("calendar-absent", "The chosen calendar isn't known.", draft(calendar=None))
c("calendar-read-only", "A read-only calendar can't take the event.", draft(calendar=calendar(writable=False)))
c("calendar-before-zone", "No calendar is reported before a bad zone.", draft(calendarID="", timeZone="Mars/Olympus"))

# Time zone.
c("zone-unknown", "An unknown zone.", draft(timeZone="Mars/Olympus"))
c("zone-empty", "No zone.", draft(timeZone=""))
c("zone-local", "Local is no zone the Node takes.", draft(timeZone="Local"))
c("zone-lowercase", "Zone names are exact.", draft(timeZone="europe/berlin"))
c("zone-utc-plus-one", "UTC+1 is no IANA zone (Foundation reads it as GMT+0100).", draft(timeZone="UTC+1"))
c("zone-gmt-offset", "Nor is GMT+0100.", draft(timeZone="GMT+0100"))

# Timed interval.
c("timed-end-equals-start", "A timed event must end after it starts.", draft(end="2026-03-10T09:00:00+01:00"))
c("timed-end-before-start", "An end before the start.", draft(end="2026-03-10T08:00:00+01:00"))
c("timed-same-wire-second", "Within one second the wire's whole seconds are equal: no interval.", draft(start="2026-03-10T09:00:00.200+01:00", end="2026-03-10T09:00:00.700+01:00"))
c("timed-fractions-dropped", "The wire carries whole seconds, the fraction dropped.", draft(start="2026-03-10T09:00:00.700+01:00", end="2026-03-10T10:00:00.300+01:00"))
c("timed-one-year", "Exactly one year is the longest event.", draft(end="2027-03-10T09:00:00+01:00"))
c("timed-one-year-and-a-second", "A second longer is out of range.", draft(end="2027-03-10T09:00:01+01:00"))
c("timed-366-days-common-year", "366 days is longer than a common year.", draft(end="2027-03-11T09:00:00+01:00"))
c("timed-366-days-leap-year", "366 days is a leap year.", draft(start="2027-03-10T09:00:00+01:00", end="2028-03-10T09:00:00+01:00"))
c("timed-leap-day-plus-a-year", "A year from 29 February runs to 1 March, as Go's AddDate normalises it.", draft(start="2028-02-29T10:00:00Z", end="2029-03-01T10:00:00Z", timeZone="UTC"))
c("timed-year-across-dst", "A year is a calendar year in the zone, not 365 × 24 hours.", draft(start="2026-03-01T09:00:00+01:00", end="2027-03-01T09:00:00+01:00"))
c("timed-first-1970", "The first instant of 1970 in the zone starts in range.", draft(start="1970-01-01T00:00:00Z", end="1970-01-01T01:00:00Z", timeZone="UTC"))
c("timed-1969-in-zone", "1970 in UTC is still 1969 in New York.", draft(start="1970-01-01T03:00:00Z", end="1970-01-01T04:00:00Z", timeZone="America/New_York"))
c("timed-2100", "A start late in 2100 is in range, and may end in 2101.", draft(start="2100-12-31T23:00:00Z", end="2101-01-01T01:00:00Z", timeZone="UTC"))
c("timed-2101", "A start in 2101 is out of range.", draft(start="2101-01-01T00:00:00Z", end="2101-01-01T01:00:00Z", timeZone="UTC"))
c("timed-dst-spring-forward", "Across the spring change each end keeps its own offset.", draft(start="2026-03-29T01:30:00+01:00", end="2026-03-29T03:30:00+02:00"))
c("timed-dst-fold-second", "The second 02:30 of a fold is named by its offset.", draft(start="2026-10-25T02:30:00+01:00", end="2026-10-25T03:30:00+01:00"))
c("order-interval-before-range", "A backwards interval wins over the range.", draft(start="2101-01-01T00:00:00Z", end="2100-12-31T00:00:00Z", timeZone="UTC"))
c("order-range-before-guests", "The range is checked before the guests.", draft(start="2101-01-01T00:00:00Z", end="2101-01-01T01:00:00Z", timeZone="UTC", guests=["nobody"]))

# All-day.
c("all-day-one-day", "An all-day event's end is the exclusive next day.", all_day("2026-03-10T00:00:00+01:00", "2026-03-11T00:00:00+01:00"))
c("all-day-three-days", "Three days.", all_day("2026-03-10T00:00:00+01:00", "2026-03-13T00:00:00+01:00"))
c("all-day-from-timed-times", "Times inside one day cover that day.", all_day("2026-03-10T09:00:00+01:00", "2026-03-10T10:00:00+01:00"))
c("all-day-empty-range", "An empty range is its one day.", all_day("2026-03-10T00:00:00+01:00", "2026-03-10T00:00:00+01:00"))
c("all-day-end-inside-a-day", "An end inside a day takes that day in.", all_day("2026-03-10T09:00:00+01:00", "2026-03-12T15:00:00+01:00"))
c("all-day-backwards", "An end on an earlier day.", all_day("2026-03-10T00:00:00+01:00", "2026-03-09T00:00:00+01:00"))
c("all-day-dst-day", "The 23-hour day of the spring change is one day.", all_day("2026-03-29T00:00:00+01:00", "2026-03-30T00:00:00+02:00"))
c("all-day-new-york", "Days are the draft zone's days.", all_day("2026-03-10T00:00:00-04:00", "2026-03-11T00:00:00-04:00", timeZone="America/New_York"))
c("all-day-one-year", "A year of days is the longest.", all_day("2026-03-10T00:00:00+01:00", "2027-03-10T00:00:00+01:00"))
c("all-day-year-and-a-day", "A day more is out of range.", all_day("2026-03-10T00:00:00+01:00", "2027-03-11T00:00:00+01:00"))
c("all-day-end-inside-past-a-year", "The whole days decide the range, not the times the draft holds.", all_day("2026-03-10T00:00:00+01:00", "2027-03-10T12:00:00+01:00"))
c("all-day-1969", "31 December 1969 is out of range.", all_day("1969-12-31T00:00:00Z", "1970-01-01T00:00:00Z", timeZone="UTC"))

# Guests.
c("guests-normalized", "Guests are trimmed, taken out of a display name and lowercased.", draft(guests=["  Ann@Example.COM ", "Bob Smith <BOB@example.com>"]))
c("guests-deduplicated", "The same address twice is one guest, in first-seen order.", draft(guests=["b@example.com", "a@example.com", "B@Example.com"]))
c("guest-no-at", "Not an address.", draft(guests=["ann"]))
c("guest-no-dot-in-domain", "A domain needs a dot.", draft(guests=["ann@localhost"]))
c("guest-quoted-local-part", "A quoted local part isn't taken.", draft(guests=['"ann smith"@example.com']))
c("guest-double-dot", "An empty atom.", draft(guests=["ann..smith@example.com"]))
c("guest-reported-as-given", "The problem names the guest as typed.", draft(guests=["ok@example.com", " Bad Guest "]))
c("guest-non-ascii", "A non-ASCII address is valid; it is lowercased like any other.", draft(guests=["ZOË@Exämple.de"]))
c("guest-320-bytes", "320 bytes is the longest address.", draft(guests=["a" * 308 + "@example.com"]))
c("guest-321-bytes", "321 bytes is too long.", draft(guests=["a" * 309 + "@example.com"]))
c("guest-non-ascii-over-320-bytes", "The limit is in UTF-8 bytes: 172 characters of 332 bytes are too long.", draft(guests=["ü" * 160 + "@example.com"]))
c("guests-50", "50 guests.", draft(guests=guests(50)))
c("guests-51", "51 are too many.", draft(guests=guests(51)))
c("guests-51-with-a-duplicate", "Guests are counted after deduplication.", draft(guests=guests(50) + ["GUEST000@example.com"]))
c("order-invalid-guest-before-count", "An invalid guest is reported before the count.", draft(guests=guests(51) + ["nobody"]))
c("guest-final-sigma", "Lowercasing maps each scalar alone: a final capital sigma is σ, not ς.", draft(guests=["ΟΔΟΣ@Example.gr"]))
c("guest-dotted-capital-i", "A dotted capital I lowercases to i and a combining dot (full mapping).", draft(guests=["İLKER@Example.com"]))
c("guest-sigma-every-position", "Capital sigma before a dot, at the end of the local part and in the domain.", draft(guests=["ΣΑΣ.Σ@ΣΑΣ.gr"]))

# Repeat presets go to the wire as chosen.
c("repeat-weekly", "Weekly.", draft(repeat="weekly"))
c("repeat-monthly-31st", "Monthly from the 31st.", draft(start="2026-03-31T09:00:00+02:00", end="2026-03-31T10:00:00+02:00", repeat="monthly"))
c("repeat-weekdays-on-a-saturday", "Weekdays from a Saturday is still sent.", draft(start="2026-03-14T09:00:00+01:00", end="2026-03-14T10:00:00+01:00", repeat="weekdays"))
c("repeat-yearly-all-day", "A yearly all-day event.", all_day("2028-02-29T00:00:00+01:00", "2028-03-01T00:00:00+01:00", repeat="yearly"))

# Meeting links.
MEET = calendar(meet=True)
ZOOM = "https://us02web.zoom.us/j/1234567890"
c("meet-offered", "Google Meet on a calendar that offers it.", draft(meeting="google_meet", calendar=MEET))
c("meet-not-offered", "Google Meet on a calendar that doesn't.", draft(meeting="google_meet"))
c("meet-calendar-first", "No calendar is reported before Meet.", draft(meeting="google_meet", calendarID="cal-other"))
# The personal meeting link (meeting "zoom", the wire's first name for it): any service's room, http or https.
c("zoom-no-link", "The meeting link without a saved link.", draft(meeting="zoom"))
c("meeting-link-http", "A plain http link is taken as typed.", draft(meeting="zoom", zoomLink="http://meet.jit.si/PlainpostTeam"))
c("meeting-link-other-scheme", "Only http and https.", draft(meeting="zoom", zoomLink="ftp://zoom.us/j/1234567890"))
c("meeting-link-no-scheme", "A link without its scheme.", draft(meeting="zoom", zoomLink="zoom.us/j/1234567890"))
c("meeting-link-google-meet", "A Google Meet room.", draft(meeting="zoom", zoomLink="https://meet.google.com/abc-defg-hij"))
c("meeting-link-teams", "A Teams meeting with escapes in its path and query.", draft(meeting="zoom", zoomLink="https://teams.microsoft.com/l/meetup-join/19%3ameeting_x%40thread.v2/0?context=%7b%7d"))
c("meeting-link-any-host", "Any host: the link is the person's own room.", draft(meeting="zoom", zoomLink="https://zoom.us.example.com/j/1"))
c("meeting-link-no-path", "A link without a path.", draft(meeting="zoom", zoomLink="https://whereby.example"))
c("meeting-link-user", "A link carrying a user.", draft(meeting="zoom", zoomLink="https://me@whereby.com/room"))
c("meeting-link-port", "A link with a port.", draft(meeting="zoom", zoomLink="https://meet.example.com:8443/room"))
c("meeting-link-bad-host", "A host with an underscore.", draft(meeting="zoom", zoomLink="https://meet_example.com/room"))
c("meeting-link-broken-utf8", "A path whose escapes aren't UTF-8.", draft(meeting="zoom", zoomLink="https://zoom.us/%FF"))
c("zoom-fills-location", "The meeting link fills an empty location and leads the notes.", draft(meeting="zoom", zoomLink=ZOOM))
c("zoom-keeps-location", "A location is kept; the notes follow the link line.", draft(meeting="zoom", zoomLink=ZOOM, location="Room 4", notes="Agenda"))
c("zoom-link-trimmed", "The saved link is trimmed.", draft(meeting="zoom", zoomLink="  https://zoomgov.com/j/42  "))
c("zoom-notes-over-limit", "The link line can push the notes over their limit.", draft(meeting="zoom", zoomLink=ZOOM, notes="n" * 15990))
c("zoom-on-a-meet-calendar", "The meeting link on a calendar that also offers Meet.", draft(meeting="zoom", zoomLink=ZOOM, calendar=MEET))
c("zoom-link-unused", "A saved link without the meeting-link choice changes nothing.", draft(zoomLink=ZOOM))
c("zoom-space-in-path", "A space in the path.", draft(meeting="zoom", zoomLink="https://zoom.us/j/1 2"))
c("zoom-non-ascii-path", "A non-ASCII character in the path.", draft(meeting="zoom", zoomLink="https://zoom.us/j/ü"))
c("zoom-pipe-in-query", "A pipe in the query.", draft(meeting="zoom", zoomLink="https://zoom.us/j/1?pwd=a|b"))
c("zoom-broken-escape", "A percent sign that isn't an escape.", draft(meeting="zoom", zoomLink="https://zoom.us/j/1?pwd=%zz"))
c("zoom-two-fragments", "Two fragment marks.", draft(meeting="zoom", zoomLink="https://zoom.us/j/1#a#b"))
c("zoom-brackets-in-path", "Square brackets in the path.", draft(meeting="zoom", zoomLink="https://zoom.us/j/[1]"))
c("zoom-sub-delims-kept", "Escapes and RFC 3986 sub-delimiters in the query.", draft(meeting="zoom", zoomLink="https://zoom.us/j/1?pwd=a%20b&x=1;y=(2)*!$'+,"))
c("zoom-empty-port", "An empty port after the colon.", draft(meeting="zoom", zoomLink="https://zoom.us:/j/1"))
c("zoom-path-one-grapheme", "A path of one character made of two scalars (a slash and a combining accent).", draft(meeting="zoom", zoomLink="https://zoom.us/%CC%81"))

FILES = [
    {
        "file": "draft-v1.json",
        "description": (
            "The event editor's draft → the wire create or the first problem (core-api-v1 ValidateCalendarDraft's "
            "request and result without kind). Captured from Swift's CalendarEventDraft.wireCreate (cases in "
            "Scripts/contract-vectors/calendar_draft.py); since P7-t1 read through the core's ValidateCalendarDraft by "
            "Tests/PlainpostCoreBridgeTests/CalendarDraftVectorTests.swift. Go reads it in core/calendar/admission "
            "(ValidateDraft, TestVectorCalendarDraft)."
        ),
        "cases": cases,
    }
]
