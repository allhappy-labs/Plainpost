"""reminder-date-v1 cases: ReminderDateParser, what's typed in Remind Me's field (Swift capture, Spec E, E-5).

Every case names its now (RFC 3339 UTC), IANA time zone and locale. The locale decides two things only: a numeric
date's order (month first in the US) and whether "9:30" on its own is a time (on a 24-hour clock it is).
"""

WED = "2026-11-04T09:00:00Z"  # Wednesday 4 November 2026, 10:00 in Berlin
SAT = "2026-11-07T10:00:00Z"  # Saturday 7 November, 11:00 in Berlin
SUN = "2026-11-08T10:00:00Z"  # Sunday 8 November
MON = "2026-11-09T10:00:00Z"  # Monday 9 November
BERLIN = "Europe/Berlin"
NEW_YORK = "America/New_York"
US, GB, DE = "en_US", "en_GB", "de_DE"

cases = []


def c(id, doc, text, now=WED, tz=BERLIN, locale=GB):
    cases.append({"id": id, "doc": doc, "input": {"text": text, "now": now, "timeZone": tz, "locale": locale}})


# Empty and unreadable
c("empty", "Nothing typed is empty, not unparseable.", "")
c("only-separators", "Spaces and commas alone are empty.", " , ,  ")
c("unknown-word", "A word the parser doesn't know is unparseable.", "someday")
c("partial-parse-refused", "Every word must be understood: no partial parse.", "tomorrow maybe")
c("non-ascii-refused", "Non-ASCII letters are unparseable.", "morgen früh")
c("punctuation-refused", "Punctuation other than ':' and '/' is unparseable.", "tomorrow!")
c("case-insensitive", "Words fold case.", "TOMORROW")

# Named days
c("tomorrow-default-hour", "A day without a time is 08:00.", "tomorrow")
c("tmrw", "tmrw is tomorrow.", "tmrw")
c("today-later", "today is 08:00 today, so it's gone by 10:00.", "today")
c("today-early", "today before 08:00 is 08:00 today.", "today", now="2026-11-04T05:00:00Z")
c("today-with-time", "today with a later time.", "today 5pm")
c("today-time-passed", "A day that names today doesn't roll when its time has passed.", "today 9am")
c("tonight", "tonight is 20:00 today.", "tonight")
c("tonight-with-time", "tonight takes an evening time.", "tonight 9pm")
c("tonight-at-time", "tonight takes 'at'.", "tonight at 7:30pm")
c("tonight-afternoon-time", "tonight with a time before 17:00 contradicts itself.", "tonight 3pm")
c("tonight-at-five", "17:00 is the earliest tonight.", "tonight 5pm")
c("tonight-passed", "tonight after 20:00 is gone and doesn't roll.", "tonight", now="2026-11-04T19:30:00Z")
c("tonight-twice", "tonight once only.", "tonight tonight")
c("tonight-with-day", "tonight can't take another day.", "tonight tomorrow")
c("eod", "eod is 17:00 today.", "eod")
c("eod-passed", "eod after 17:00 is gone.", "eod", now="2026-11-04T16:30:00Z")
c("eod-with-time", "eod can't take a time.", "eod 3pm")

# Times
c("tomorrow-meridian", "tomorrow 9am.", "tomorrow 9am")
c("tomorrow-at-meridian", "'at' may precede a time.", "tomorrow at 9am")
c("time-first", "A time may come before the day.", "9am tomorrow")
c("tomorrow-bare-number", "'tomorrow 9' could be morning or evening: unparseable.", "tomorrow 9")
c("tomorrow-bare-number-24h", "A bare number isn't a time even on a 24-hour clock.", "tomorrow 9", locale=DE)
c("clock-12h-ambiguous", "'9:30' on a 12-hour clock could be either: unparseable.", "tomorrow 9:30", locale=US)
c("clock-24h", "'9:30' on a 24-hour clock is 09:30.", "tomorrow 9:30", locale=GB)
c("clock-24h-de", "German uses a 24-hour clock.", "tomorrow 21:15", locale=DE)
c("clock-leading-zero-12h", "A leading zero makes '09:30' a 24-hour time anywhere.", "tomorrow 09:30", locale=US)
c("clock-afternoon-12h", "An hour from 13 is unambiguous anywhere.", "tomorrow 13:45", locale=US)
c("clock-with-meridian-12h", "'9:30pm' is unambiguous.", "tomorrow 9:30pm", locale=US)
c("clock-minute-out-of-range", "Minutes stop at 59.", "tomorrow 9:60")
c("clock-hour-24", "24:00 isn't a time.", "tomorrow 24:00")
c("clock-one-digit-minute", "Minutes have two digits.", "tomorrow 9:5")
c("meridian-hour-13", "13pm isn't a time.", "tomorrow 13pm")
c("meridian-hour-0", "0am isn't a time.", "tomorrow 0am")
c("twelve-am", "12am is midnight.", "tomorrow 12am")
c("twelve-pm", "12pm is noon.", "tomorrow 12pm")
c("noon", "noon is 12:00.", "tomorrow noon")
c("at-noon", "'at noon' too.", "tomorrow at noon")
c("midnight-rolls", "midnight alone is 00:00, already past today, so tomorrow's.", "midnight")
c("time-only-later-today", "A time alone is today when it's still ahead.", "5pm")
c("time-only-rolls-to-tomorrow", "A time alone that has passed is tomorrow's.", "9am")
c("two-times", "Two times are refused.", "9am 10am")
c("two-days", "Two days are refused.", "tomorrow friday")
c("at-alone", "'at' needs a time.", "tomorrow at")
c("on-not-understood", "'on' isn't part of the grammar.", "on friday")

# Dayparts
c("this-morning-passed", "this morning at 10:00 is gone and doesn't roll.", "this morning")
c("this-afternoon", "this afternoon is 13:00 today.", "this afternoon")
c("this-evening", "this evening is 18:00 today.", "this evening")
c("tomorrow-morning", "morning is 08:00.", "tomorrow morning")
c("tomorrow-afternoon", "afternoon is 13:00.", "tomorrow afternoon")
c("tomorrow-evening", "evening is 18:00.", "tomorrow evening")
c("tomorrow-night", "night is 20:00.", "tomorrow night")
c("morning-alone-rolls", "A daypart alone that has passed is tomorrow's.", "morning")
c("evening-alone", "A daypart alone still ahead is today's.", "evening")
c("at-daypart-refused", "Dayparts don't take 'at'.", "tomorrow at morning")

# Weekdays (now is Wednesday)
c("weekday-later-this-week", "A bare weekday is the next one.", "friday")
c("weekday-short", "fri is friday.", "fri")
c("weekday-abbreviations", "thurs is thursday.", "thurs")
c("weekday-earlier-this-week", "A weekday already gone this week is next week's.", "monday")
c("weekday-today-no-time", "A bare weekday that is today means next week's.", "wednesday")
c("weekday-today-with-later-time", "Today's weekday with a time still ahead is today.", "wednesday 5pm")
c("weekday-today-with-past-time", "Today's weekday with a time already gone rolls a week.", "wednesday 9am")
c("this-weekday", "this friday is this week's.", "this friday")
c("this-weekday-today", "this wednesday is today at 08:00, gone by 10:00.", "this wednesday")
c("next-weekday", "next friday is next week's friday.", "next friday")
c("next-weekday-monday", "next monday is next week's monday.", "next monday")
c("weekday-with-time", "A weekday and a time.", "friday 3pm")
c("weekday-time-first", "A time, then a weekday.", "3pm friday")
c("weekend", "weekend is Saturday 08:00.", "weekend")
c("this-weekend", "this weekend is the same.", "this weekend")
c("weekend-on-saturday-passed", "On Saturday after 08:00 weekend rolls to the next Saturday.", "weekend", now=SAT)
c("weekend-on-sunday", "On Sunday weekend is next Saturday.", "weekend", now=SUN)

# Next week / month
c("next-week", "next week is next Monday 08:00.", "next week")
c("next-week-from-sunday", "From a Sunday, next week is tomorrow.", "next week", now=SUN)
c("next-week-from-monday", "From a Monday, next week is seven days on.", "next week", now=MON)
c("next-week-with-time", "next week with a time.", "next week 9am")
c("next-month", "next month is the same day a month on, 08:00.", "next month")
c("next-month-clamps", "A month on from 31 January is 28 February.", "next month", now="2027-01-31T10:00:00Z")
c("next-alone", "next needs week, month or a weekday.", "next")
c("next-year-refused", "next year isn't understood.", "next year")

# Offsets
c("in-hours-exact", "Hours are added exactly.", "in 2 hours")
c("in-minutes", "in 30 minutes.", "in 30 minutes")
c("in-one-minute", "One minute ahead is the shortest allowed.", "in 1 min")
c("in-an-hour", "'an' counts one.", "in an hour")
c("in-count-word", "Count words up to twelve.", "in three days")
c("in-days-at-default-hour", "Days land at 08:00.", "in 2 days")
c("in-days-with-time", "Days take a time.", "in 2 days at 5pm")
c("in-hours-with-time", "Hours can't take a time.", "in 2 hours 9am")
c("in-week", "in a week.", "in a week")
c("in-weeks", "in 2 weeks.", "in 2 weeks")
c("in-months", "in 3 months.", "in 3 months")
c("in-zero", "A count must be positive.", "in 0 days")
c("in-no-unit", "A count needs a unit.", "in 3")
c("in-unknown-unit", "Years aren't a unit.", "in 2 years")
c("short-hours", "'2h' needs no 'in'.", "2h")
c("short-days", "'3d' lands at 08:00.", "3d")
c("short-week", "'1w'.", "1w")
c("short-minutes-refused", "'30m' could be minutes or months: not a short unit.", "30m")
c("in-24-months", "24 months is within the two-year limit.", "in 24 months")
c("in-25-months", "25 months is past it.", "in 25 months")
c("in-days-past-limit", "800 days is past two years.", "in 800 days")
c("in-days-way-past-limit", "Absurd counts are refused.", "in 99999 days")
c("in-hours-overflow", "A count whose seconds overflow is refused.", "in 9999999999999999 hours")
c("number-too-big", "A number past 64 bits is unreadable.", "in 99999999999999999999 days")

# Dates
c("month-day", "nov 20 is this year's.", "nov 20")
c("month-day-ordinal", "nov 20th.", "nov 20th")
c("month-day-wrong-ordinal", "nov 20st isn't an ordinal of 20.", "nov 20st")
c("month-day-full-name", "Full month names.", "december 1")
c("day-month", "20 nov.", "20 nov")
c("day-ordinal-of-month", "3rd of dec.", "3rd of dec")
c("day-of-month-needs-ordinal", "'3 of dec' needs the ordinal.", "3 of dec")
c("month-day-past-rolls-year", "A date already gone this year is next year's.", "nov 1")
c("month-day-today-passed", "Today's date at 08:00, gone by 10:00, is next year's.", "nov 4")
c("month-day-with-time", "A date and a time.", "nov 20 3pm")
c("month-then-time-is-not-a-day", "nov 3pm is a month and a time: no day.", "nov 3pm")
c("month-day-year", "nov 3 2027.", "nov 3 2027")
c("month-day-past-year", "A past year doesn't roll.", "nov 3 2026")
c("month-day-year-too-far", "Past two years ahead is refused.", "nov 3 2029")
c("month-day-short-year", "A two-digit year isn't a year.", "nov 3 27")
c("feb-30", "30 February doesn't exist.", "feb 30")
c("feb-29-not-leap", "29 February 2027 doesn't exist, so it isn't rolled into.", "feb 29", now="2027-01-10T10:00:00Z")
c("feb-29-leap", "29 February 2028 exists.", "feb 29", now="2028-01-10T10:00:00Z")
c("weekday-checks-date", "A weekday before a date checks it.", "fri nov 13")
c("weekday-contradicts-date", "A weekday that disagrees with the date is refused.", "thu nov 13")
c("weekday-day-month", "fri, 13 nov with a comma.", "fri, 13 nov")
c("fraction-day-first", "3/4 is 3 April outside the US.", "3/4")
c("fraction-month-first", "3/4 is 4 March in the US.", "3/4", locale=US)
c("fraction-invalid-month", "25/12 in the US has no month 25.", "25/12", locale=US)
c("fraction-day-first-christmas", "25/12 is Christmas day-first.", "25/12", locale=DE)
c("fraction-three-parts", "3/4/5 is refused.", "3/4/5")
c("fraction-with-time", "A numeric date and a time.", "25/12 9am")

# Time zones and DST
c("new-york-tomorrow", "tomorrow is local: 08:00 in New York.", "tomorrow", tz=NEW_YORK, locale=US)
c("late-evening-tomorrow-is-local-day", "At 23:30 local, tomorrow is the next local day even if UTC has rolled.", "tomorrow", now="2026-11-04T22:30:00Z")
c("tokyo-tomorrow", "Tokyo is ahead of UTC.", "tomorrow", now="2026-11-04T16:00:00Z", tz="Asia/Tokyo")
c("berlin-spring-forward-skipped-time", "02:30 doesn't exist in Berlin on 29 March 2026: unparseable.", "tomorrow 2:30", now="2026-03-28T10:00:00Z")
c("berlin-spring-forward-after-gap", "03:30 that day exists, at +02:00.", "tomorrow 3:30", now="2026-03-28T10:00:00Z")
c("berlin-spring-forward-default-hour", "08:00 on the short day is 06:00 UTC.", "tomorrow", now="2026-03-28T10:00:00Z")
c("berlin-spring-forward-hours-exact", "Hours stay exact across the change.", "in 24 hours", now="2026-03-28T10:00:00Z")
c("berlin-spring-forward-day-keeps-wall-clock", "A day later keeps 08:00 local across the change.", "in 1 day", now="2026-03-28T10:00:00Z")
c("berlin-fall-back-repeated-time", "02:30 happens twice in Berlin on 25 October 2026.", "tomorrow 2:30", now="2026-10-24T10:00:00Z")
c("berlin-fall-back-default-hour", "08:00 on the long day is 07:00 UTC.", "tomorrow", now="2026-10-24T10:00:00Z")
c("new-york-spring-forward-skipped-time", "2:30am doesn't exist in New York on 8 March 2026.", "tomorrow 2:30am", now="2026-03-07T15:00:00Z", tz=NEW_YORK, locale=US)
c("new-york-spring-forward-after-gap", "3:30am that day exists, at -04:00.", "tomorrow 3:30am", now="2026-03-07T15:00:00Z", tz=NEW_YORK, locale=US)
c("new-york-fall-back-repeated-time", "1:30am happens twice in New York on 1 November 2026.", "tomorrow 1:30am", now="2026-10-31T15:00:00Z", tz=NEW_YORK, locale=US)
c("new-york-fall-back-next-week", "next week across the change keeps 08:00 local.", "next week", now="2026-10-31T15:00:00Z", tz=NEW_YORK, locale=US)
c("new-york-fall-back-hours-exact", "in 2 hours across 01:00 EDT adds exactly two hours.", "in 2 hours", now="2026-11-01T05:30:00Z", tz=NEW_YORK, locale=US)
c("new-york-time-rolls-across-gap", "A time alone that has passed rolls to tomorrow even on the short day.", "9am", now="2026-03-07T15:00:00Z", tz=NEW_YORK, locale=US)

FAMILY = "reminder-date-v1"
FILES = [{
    "file": "parse-v1.json",
    "description": "ReminderDateParser: text typed in Remind Me's field, with now, an IANA time zone and a locale, to the time it means (UTC, plus the local wall clock for reading), empty, or unparseable. Captured from the Swift parser (deleted in P5-S2b); read through the core by Tests/PlainpostDBTests/CoreReminderDateVectorTests.swift, and by Services/PlainpostGo/core/policy/reminderdate (TestVectorReminderDate), the Go core's port.",
    "cases": cases,
}]
