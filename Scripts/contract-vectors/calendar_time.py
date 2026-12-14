"""calendar-time-v1 cases: an event's start and end CalendarTimes, read in a view zone, as instants and days (Swift
capture, phase 7 plan P7-v3).

Swift's `CalendarWeekLayout.date(_:calendar:)` (removed in P7-t1) twinned the core's time resolution (`core/calendar`'s CalendarTime
parsing; decision 11's `startInstant`/`endInstant` and, for an all-day event, `startDay`/`endDay` in the requested
zone). A `date` is a civil day in the view zone; a `date_time` with an offset is that instant, which must agree with
its zone; a wall `date_time` is read in its zone (the first of a fold's two, none in a gap), or in the view zone when
it floats (zone ""). Go reads it in core/calendar (`ResolveTimes`, TestVectorCalendarTime, P7-v3 Go half). Since
P7-t1 the Swift display reader is gone: the apps resolve times through the core (`ResolveCalendarTimes`), and the
Swift reader (PlainpostCoreBridgeTests' CalendarTimeVectorTests) runs every case through it. The 11 cases the old
reader didn't meet (its leniencies the wire never carries) are met now; their expects stay the core's.
"""

FAMILY = "calendar-time-v1"

BERLIN = "Europe/Berlin"
NEW_YORK = "America/New_York"


def timed(value, zone=BERLIN):
    return {"kind": "date_time", "value": value, "timezone": zone}


def day(value, zone=BERLIN):
    return {"kind": "date", "value": value, "timezone": zone}


cases = []


def c(id, doc, start, end, view=BERLIN, pending=None, expect=None):
    case = {"id": id, "doc": doc, "input": {"start": start, "end": end, "viewTimeZone": view}, }
    if pending:
        case["pending"] = pending
    if expect is not None:
        case["expect"] = expect
    cases.append(case)


REFUSED_START = {"refused": "start"}
REFUSED_END = {"refused": "end"}

# Offset date_times: the instant they name.
c("offset-berlin", "An offset date_time is its instant.", timed("2026-03-10T09:00:00+01:00"), timed("2026-03-10T10:00:00+01:00"))
c("offset-other-view", "The view zone doesn't move an instant.", timed("2026-03-10T09:00:00+01:00"), timed("2026-03-10T10:00:00+01:00"), view=NEW_YORK)
c("offset-utc-z", "Z in UTC.", timed("2026-03-10T08:00:00Z", "UTC"), timed("2026-03-10T09:00:00Z", "UTC"))
c("offset-fraction", "Fractional seconds are kept to the millisecond.", timed("2026-03-10T09:00:00.250+01:00"), timed("2026-03-10T10:00:00.750+01:00"))
c("offset-fold-first", "The first 02:30 of the autumn fold.", timed("2026-10-25T02:30:00+02:00"), timed("2026-10-25T03:30:00+01:00"))
c("offset-fold-second", "The second 02:30, named by its offset.", timed("2026-10-25T02:30:00+01:00"), timed("2026-10-25T03:30:00+01:00"))
c("offset-etc-gmt-plus-5", "Etc/GMT+5 is UTC-05:00.", timed("2026-03-10T09:00:00-05:00", "Etc/GMT+5"), timed("2026-03-10T10:00:00-05:00", "Etc/GMT+5"))
c("offset-chatham", "Chatham's +13:45 in its summer.", timed("2026-01-10T09:00:00+13:45", "Pacific/Chatham"), timed("2026-01-10T10:00:00+13:45", "Pacific/Chatham"))
c("offset-multi-day", "A timed event over two nights.", timed("2026-03-10T22:00:00+01:00"), timed("2026-03-12T02:00:00+01:00"))
c("offset-zero-length", "A zero-length event resolves; ordering is the layout's business.", timed("2026-03-10T09:00:00+01:00"), timed("2026-03-10T09:00:00+01:00"))
c("offset-wrong-for-zone", "An offset the zone doesn't have at that instant is refused.", timed("2026-03-10T09:00:00+02:00"), timed("2026-03-10T10:00:00+01:00"),
  expect=REFUSED_START)
c("offset-wrong-in-summer", "Berlin is +02:00 in July, not +01:00.", timed("2026-07-10T09:00:00+02:00"), timed("2026-07-10T10:00:00+01:00"),
  expect=REFUSED_END)
c("offset-without-colon", "RFC 3339 offsets have a colon.", timed("2026-03-10T09:00:00+0100"), timed("2026-03-10T10:00:00+01:00"),
  expect=REFUSED_START)
c("offset-lowercase-t", "The date and time are separated by T.", timed("2026-03-10t09:00:00+01:00"), timed("2026-03-10T10:00:00+01:00"))
c("offset-leap-second", "Second 60 is no time.", timed("2026-06-30T23:59:60Z", "UTC"), timed("2026-07-01T01:00:00Z", "UTC"))

# Wall date_times in their own zone.
c("wall-berlin", "A wall time is read in its zone.", timed("2026-03-10T09:00:00"), timed("2026-03-10T10:00:00"), view=NEW_YORK)
c("wall-etc-gmt-plus-5", "Etc/GMT+5's wall clock is five hours behind UTC.", timed("2026-03-10T09:00:00", "Etc/GMT+5"), timed("2026-03-10T10:00:00", "Etc/GMT+5"))
c("wall-utc", "UTC is a zone.", timed("2026-03-10T09:00:00", "UTC"), timed("2026-03-10T10:00:00", "UTC"))
c("wall-kolkata", "A half-hour zone.", timed("2026-03-10T09:00:00", "Asia/Kolkata"), timed("2026-03-10T10:00:00", "Asia/Kolkata"))
c("wall-kathmandu", "A quarter-hour zone.", timed("2026-03-10T09:00:00", "Asia/Kathmandu"), timed("2026-03-10T10:00:00", "Asia/Kathmandu"))
c("wall-dst-gap", "02:30 doesn't exist on the spring-change day in Berlin.", timed("2026-03-29T02:30:00"), timed("2026-03-29T04:00:00"))
c("wall-dst-fold-berlin", "A wall time in the autumn fold is its first occurrence (RFC 5545).", timed("2026-10-25T02:30:00"), timed("2026-10-25T04:00:00"))
c("wall-dst-fold-new-york", "The same west of UTC.", timed("2026-11-01T01:30:00", NEW_YORK), timed("2026-11-01T03:00:00", NEW_YORK))
c("wall-lord-howe-gap", "Lord Howe's half-hour spring gap (02:00 → 02:30).", timed("2026-10-04T02:15:00", "Australia/Lord_Howe"), timed("2026-10-04T03:00:00", "Australia/Lord_Howe"))
c("wall-lord-howe-fold", "Lord Howe's half-hour autumn fold: the first 01:45.", timed("2026-04-05T01:45:00", "Australia/Lord_Howe"), timed("2026-04-05T03:00:00", "Australia/Lord_Howe"))
c("wall-minutes-only", "A wall time has seconds.", timed("2026-03-10T09:00"), timed("2026-03-10T10:00:00"),
  expect=REFUSED_START)
c("wall-fraction", "A wall time has no fraction.", timed("2026-03-10T09:00:00.500"), timed("2026-03-10T10:00:00"),
  expect=REFUSED_START)
c("wall-hour-24", "24:00 is no wall time.", timed("2026-03-10T24:00:00"), timed("2026-03-11T01:00:00"))
c("wall-end-refused", "A bad end alone is named.", timed("2026-03-10T09:00:00"), timed("2026-03-10T25:00:00"))

# Floating date_times (zone ""): the view zone's wall clock.
c("floating-berlin-view", "A floating time is the view's wall clock.", timed("2026-03-10T09:00:00", ""), timed("2026-03-10T10:00:00", ""))
c("floating-new-york-view", "The same wall clock in another view is another instant.", timed("2026-03-10T09:00:00", ""), timed("2026-03-10T10:00:00", ""), view=NEW_YORK)
c("floating-tokyo-view", "And in Tokyo.", timed("2026-03-10T09:00:00", ""), timed("2026-03-10T10:00:00", ""), view="Asia/Tokyo")
c("floating-with-offset", "A floating time carries no offset.", timed("2026-03-10T09:00:00+01:00", ""), timed("2026-03-10T10:00:00", ""),
  expect=REFUSED_START)

# Zones that aren't IANA names the wire takes.
c("zone-local", "Local is refused.", timed("2026-03-10T09:00:00", "Local"), timed("2026-03-10T10:00:00", "Local"))
c("zone-utc-plus-one", "UTC+1 is refused (Foundation reads it as GMT+0100).", timed("2026-03-10T09:00:00", "UTC+1"), timed("2026-03-10T10:00:00", "UTC+1"),
  expect=REFUSED_START)
c("zone-utc-plus-one-with-offset", "An offset value doesn't excuse its zone.", timed("2026-03-10T09:00:00+01:00", "UTC+1"), timed("2026-03-10T10:00:00+01:00", "UTC+1"),
  expect=REFUSED_START)
c("zone-lowercase", "Zone names are exact.", timed("2026-03-10T09:00:00", "europe/berlin"), timed("2026-03-10T10:00:00", "europe/berlin"))
c("zone-unknown", "An unknown zone.", timed("2026-03-10T09:00:00", "Mars/Olympus"), timed("2026-03-10T10:00:00", "Mars/Olympus"))

# All-day dates: days in the view zone.
c("all-day-one-day", "An all-day event is its days in the view zone, the end exclusive.", day("2026-03-10"), day("2026-03-11"))
c("all-day-view-new-york", "The same days start at New York's midnight in a New York view, whatever the event's zone.", day("2026-03-10"), day("2026-03-11"), view=NEW_YORK)
c("all-day-view-tokyo", "And at Tokyo's in a Tokyo view.", day("2026-03-10"), day("2026-03-11"), view="Asia/Tokyo")
c("all-day-multi-day", "A three-day event.", day("2026-03-10"), day("2026-03-13"))
c("all-day-across-dst", "Days across the spring change start at each day's own midnight.", day("2026-03-28"), day("2026-03-30"))
c("all-day-across-new-year", "Across a year end.", day("2026-12-31"), day("2027-01-02"))
c("all-day-leap-day", "29 February 2028.", day("2028-02-29"), day("2028-03-01"))
c("all-day-midnight-gap", "A day whose midnight is skipped starts at its first instant, 01:00 (Go's time.Date gives 23:00 the day before).", day("2018-11-04", "America/Sao_Paulo"), day("2018-11-05", "America/Sao_Paulo"), view="America/Sao_Paulo")
c("all-day-impossible-date", "30 February is no day.", day("2026-02-30"), day("2026-03-01"))
c("all-day-not-zero-padded", "Dates are zero-padded.", day("2026-3-10"), day("2026-03-11"))
c("all-day-with-a-time", "A date has no time.", day("2026-03-10T00:00:00"), day("2026-03-11"))
c("all-day-zone-utc-plus-one", "A date's zone must still be a zone the wire takes.", day("2026-03-10", "UTC+1"), day("2026-03-11", "UTC+1"),
  expect=REFUSED_START)
c("all-day-zone-local", "Local is refused for a date too.", day("2026-03-10", "Local"), day("2026-03-11", "Local"),
  expect=REFUSED_START)
c("all-day-zone-empty", "A date names its zone (only a date_time floats).", day("2026-03-10", ""), day("2026-03-11", ""),
  expect=REFUSED_START)
c("date-time-with-a-date", "A date_time needs a time.", timed("2026-03-10"), timed("2026-03-11"))

FILES = [
    {
        "file": "time-v1.json",
        "description": (
            "An event's start and end CalendarTimes in a view zone → startInstant/endInstant (Unix ms) and, for an "
            "all-day event, startDay/endDay (end exclusive), or which end is refused. Captured from Swift's "
            "CalendarWeekLayout.date (cases in Scripts/contract-vectors/calendar_time.py); since P7-t1 read through the "
            "core's ResolveCalendarTimes by Tests/PlainpostCoreBridgeTests/CalendarTimeVectorTests.swift. Go reads it "
            "in core/calendar (ResolveTimes, TestVectorCalendarTime)."
        ),
        "cases": cases,
    }
]
