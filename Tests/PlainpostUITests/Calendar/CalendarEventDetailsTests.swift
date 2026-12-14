import Foundation
import PlainpostNodeTransport
import XCTest
@testable import PlainpostUI

/// What an event's details say and offer, both apps: the Mac's popover and the iPhone's sheet read the same presenter.
final class CalendarEventDetailsTests: XCTestCase {
    private let locale = Locale(identifier: "en_GB")
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }

    private func date(_ value: String) -> Date { ISO8601DateFormatter().date(from: value)! }

    /// A time as the details write it: the user's clock, which the system may set apart from the locale.
    private func clock(_ value: String, zone: String = "Europe/Zurich") -> String {
        var style = Date.FormatStyle(date: .omitted, time: .shortened)
        style.timeZone = TimeZone(identifier: zone)!
        style.locale = locale
        return date(value).formatted(style)
    }

    private func event(
        organizer: String = "anna@example.test", attendee: String = "me@example.test", response: NodeCalendarParticipation = .accepted,
        location: String = "", notes: String = "", conference: String = "", providerLink: String = "", threadID: String = "",
        editable: Bool = false, cancelled: Bool = false
    ) -> NodeCalendarEvent {
        .init(
            id: "e", connectionID: "c", calendarID: "work", recurrenceID: "", organizer: organizer, revision: "1", sequence: 0, stamp: "",
            title: "Sync", location: location, notes: notes, start: .init(kind: .dateTime, value: "2026-11-16T16:00:00+01:00", timezone: "Europe/Zurich"),
            end: .init(kind: .dateTime, value: "2026-11-16T17:00:00+01:00", timezone: "Europe/Zurich"), recurring: false, cancelled: cancelled,
            attendeeAddress: attendee, response: response, canEditOccurrence: editable, canEditSeries: false, canRespond: false,
            disabledReason: "", threadID: threadID, messageID: "", providerLink: providerLink, conferenceURL: conference
        )
    }

    // MARK: When

    func testATimedEventSaysTheDayThenItsHoursAndLength() {
        let when = CalendarEventDetails.when(
            start: date("2026-11-16T15:00:00Z"), end: date("2026-11-16T16:00:00Z"), allDay: false, eventZone: "Europe/Zurich",
            calendar: zurich, locale: locale)
        XCTAssertEqual(when, .init(day: "Monday 16 November", time: clock("2026-11-16T15:00:00Z") + " – " + clock("2026-11-16T16:00:00Z") + " (1 h)", zone: nil))
    }

    func testAnEventOverMidnightNamesBothDays() {
        let when = CalendarEventDetails.when(
            start: date("2026-11-16T21:00:00Z"), end: date("2026-11-17T01:00:00Z"), allDay: false, calendar: zurich, locale: locale)
        XCTAssertEqual(when.day, "Mon 16 Nov – Tue 17 Nov")
        XCTAssertEqual(when.time, clock("2026-11-16T21:00:00Z") + " – " + clock("2026-11-17T01:00:00Z") + " (4 h)")
        let toMidnight = CalendarEventDetails.when(
            start: date("2026-11-16T21:00:00Z"), end: date("2026-11-16T23:00:00Z"), allDay: false, calendar: zurich, locale: locale)
        XCTAssertEqual(toMidnight.day, "Monday 16 November", "an end at midnight closes the day it started")
    }

    func testAllDayReadsAsDaysNotHours() {
        let one = CalendarEventDetails.when(
            start: date("2026-11-15T23:00:00Z"), end: date("2026-11-16T23:00:00Z"), allDay: true, calendar: zurich, locale: locale)
        XCTAssertEqual(one, .init(day: "Monday 16 November", time: "All day", zone: nil))
        let four = CalendarEventDetails.when(
            start: date("2026-11-15T23:00:00Z"), end: date("2026-11-19T23:00:00Z"), allDay: true, calendar: zurich, locale: locale)
        XCTAssertEqual(four, .init(day: "Mon 16 Nov – Thu 19 Nov", time: "All day · 4 days", zone: nil))
    }

    func testTheEventsZoneShowsOnlyWhenItsClockDiffers() {
        let start = date("2026-11-16T15:00:00Z"), end = date("2026-11-16T16:00:00Z")
        XCTAssertNil(CalendarEventDetails.zoneLine(start: start, end: end, eventZone: "Europe/Berlin", calendar: zurich, locale: locale),
                     "Berlin's clock reads as Zurich's")
        XCTAssertNil(CalendarEventDetails.zoneLine(start: start, end: end, eventZone: "", calendar: zurich, locale: locale))
        XCTAssertEqual(
            CalendarEventDetails.zoneLine(start: start, end: end, eventZone: "America/Los_Angeles", calendar: zurich, locale: locale),
            clock("2026-11-16T15:00:00Z", zone: "America/Los_Angeles") + " – " + clock("2026-11-16T16:00:00Z", zone: "America/Los_Angeles") + " Pacific Time")
    }

    func testDurationIsShort() {
        XCTAssertNil(CalendarEventDetails.duration(0))
        XCTAssertEqual(CalendarEventDetails.duration(30 * 60), "30 min")
        XCTAssertEqual(CalendarEventDetails.duration(3_600), "1 h")
        XCTAssertEqual(CalendarEventDetails.duration(90 * 60), "1 h 30 min")
        XCTAssertEqual(CalendarEventDetails.duration(28 * 3_600 + 60 * 20), "1 d 4 h", "minutes don't matter over days")
    }

    // MARK: People

    func testAGroupCalendarOrTheUserIsNoOrganizerToName() {
        XCTAssertEqual(CalendarEventDetails.organizer(event(), own: ["me@example.test"]), "anna@example.test")
        XCTAssertEqual(CalendarEventDetails.organizer(event(organizer: "mailto:Anna@Example.test"), own: []), "Anna@Example.test")
        for calendar in ["family0840324626@group.calendar.google.com", "c_188@resource.calendar.google.com", "en.uk#holiday@group.v.calendar.google.com"] {
            XCTAssertNil(CalendarEventDetails.organizer(event(organizer: calendar), own: []), calendar)
        }
        XCTAssertNil(CalendarEventDetails.organizer(event(organizer: "ME@example.test"), own: []), "the user's own event")
        XCTAssertNil(CalendarEventDetails.organizer(event(organizer: "owner@example.test", attendee: ""), own: ["owner@example.test"]))
        XCTAssertNil(CalendarEventDetails.organizer(event(organizer: ""), own: []))
    }

    func testTheResponseShowsOnlyForAnInvitationToAnswer() {
        XCTAssertNil(CalendarEventDetails.response(event(response: .none), own: []), "no response status: nothing to say")
        XCTAssertNil(CalendarEventDetails.response(event(cancelled: true), own: []))
        XCTAssertNil(CalendarEventDetails.response(event(attendee: ""), own: []))
        XCTAssertNil(CalendarEventDetails.response(event(organizer: "me@example.test"), own: []), "the user's own event")
        XCTAssertEqual(CalendarEventDetails.response(event(response: .needsAction), own: []), "Needs your response")
        XCTAssertEqual(CalendarEventDetails.response(event(), own: []), "You accepted")
        XCTAssertEqual(CalendarEventDetails.response(event(response: .declined), own: []), "You declined")
        XCTAssertNil(CalendarEventDetails.invitedAs(event(), account: "Me@example.test"), "the account's own address goes unsaid")
        XCTAssertEqual(CalendarEventDetails.invitedAs(event(attendee: "me+work@example.test"), account: "me@example.test"), "me+work@example.test")
    }

    func testAnAnswerJustGivenIsSaidOverTheEventsOwn() {
        XCTAssertEqual(CalendarEventDetails.response(event(response: .needsAction), own: [], shown: .tentative), "You said maybe")
        XCTAssertNil(CalendarEventDetails.response(event(organizer: "me@example.test"), own: [], shown: .accepted), "the user's own event")
    }

    // MARK: Calendar

    /// A Google account's own calendar is named after its address: "oleg@gmail.com · oleg@gmail.com" said it twice.
    func testTheCalendarsAccountIsSaidOnlyWhenItIsNotItsName() {
        XCTAssertEqual(CalendarEventDetails.calendarLine(name: "oleg.olhapi@gmail.com", account: "Oleg.Olhapi@gmail.com"), .init(name: "oleg.olhapi@gmail.com", account: nil))
        XCTAssertEqual(CalendarEventDetails.calendarLine(name: " mailto:me@example.test ", account: "me@example.test"), .init(name: "mailto:me@example.test", account: nil))
        XCTAssertEqual(CalendarEventDetails.calendarLine(name: "Work", account: "me@example.test"), .init(name: "Work", account: "me@example.test"))
        XCTAssertEqual(CalendarEventDetails.calendarLine(name: "Work", account: ""), .init(name: "Work", account: nil))
        XCTAssertEqual(CalendarEventDetails.calendarLine(name: "", account: "me@example.test"), .init(name: "me@example.test", account: nil))
        XCTAssertEqual(CalendarEventDetails.calendarLine(name: "", account: ""), .init(name: "Calendar", account: nil))
    }

    /// An address or a link keeps to one line (truncated in the middle) rather than break with a hyphen.
    func testAnAddressNeverWraps() {
        XCTAssertTrue(CalendarEventDetails.isUnbreakable("oleg.olhapi@gmail.com"))
        XCTAssertFalse(CalendarEventDetails.isUnbreakable("Invited as me+work@example.test"), "words wrap between them")
        XCTAssertFalse(CalendarEventDetails.isUnbreakable("Family calendar"))
        XCTAssertFalse(CalendarEventDetails.isUnbreakable("  "))
    }

    func testVoiceOverSaysNoResponseStatusOnlyWhenThereIsOne() {
        XCTAssertFalse(CalendarEventPopover.accessibilityLabel(event: event(response: .none), calendarName: "Family", calendar: zurich).contains("response"))
        XCTAssertTrue(CalendarEventPopover.accessibilityLabel(event: event(response: .needsAction), calendarName: "Work", calendar: zurich).hasSuffix(", Needs response"))
        XCTAssertTrue(CalendarEventPopover.accessibilityLabel(event: event(response: .none, cancelled: true), calendarName: "Work", calendar: zurich).hasSuffix(", Cancelled"))
    }

    // MARK: Where

    func testAVideoCallIsFoundInTheConferenceLinkTheLocationOrTheNotes() {
        XCTAssertEqual(CalendarEventDetails.meeting(event(conference: "https://meet.google.com/abc-defg-hij")),
                       .init(url: URL(string: "https://meet.google.com/abc-defg-hij")!, service: "Google Meet"))
        let zoom = CalendarEventDetails.meeting(event(location: "https://us02web.zoom.us/j/812345?pwd=x"))
        XCTAssertEqual(zoom?.service, "Zoom")
        XCTAssertEqual(zoom?.title, "Join Zoom meeting")
        let teams = CalendarEventDetails.meeting(event(notes: "Join here: https://teams.microsoft.com/l/meetup-join/19%3a1 thanks"))
        XCTAssertEqual(teams?.title, "Join Teams meeting")
        XCTAssertEqual(CalendarEventDetails.meeting(event(conference: "https://video.example.test/r/1"))?.title, "Join meeting")
        XCTAssertNil(CalendarEventDetails.meeting(event(notes: "See https://docs.example.test/plan")), "a link that isn't a call")
        // The personal meeting link Plainpost wrote into a new event's notes is a call, whatever its service.
        let personal = CalendarEventDetails.meeting(event(notes: "Join meeting: https://rooms.example.test/oleh\nAgenda"))
        XCTAssertEqual(personal?.url.absoluteString, "https://rooms.example.test/oleh")
        XCTAssertEqual(personal?.title, "Join meeting")
        XCTAssertEqual(CalendarEventDetails.meeting(event(notes: "Join meeting: https://whereby.com/oleh"))?.title, "Join Whereby")
        XCTAssertEqual(CalendarEventDetails.meeting(event(location: "https://meet.jit.si/plainpost"))?.title, "Join Jitsi Meet")
        XCTAssertEqual(CalendarEventDetails.meeting(event(location: "https://acme.webex.com/meet/oleh"))?.title, "Join Webex")
        XCTAssertNil(CalendarEventDetails.meeting(event(notes: "Join meeting: https://me:pw@rooms.example.test/x")))
        XCTAssertNil(CalendarEventDetails.meeting(event(location: "https://zoom.us.evil.example/j/1")), "a lookalike")
        XCTAssertNil(CalendarEventDetails.meeting(event(conference: "https://me:pw@meet.google.com/abc")))
        XCTAssertNil(CalendarEventDetails.meeting(event(conference: "https://meet.google.com/abc", cancelled: true)))
    }

    func testALocationThatIsOnlyALinkIsNoPlace() {
        XCTAssertEqual(CalendarEventDetails.place(event(location: " Sumatrastrasse 25, Zürich ")), "Sumatrastrasse 25, Zürich")
        XCTAssertNil(CalendarEventDetails.place(event(location: "https://us02web.zoom.us/j/812345")))
        XCTAssertNil(CalendarEventDetails.place(event()))
        let maps = try? XCTUnwrap(CalendarEventDetails.mapsURL("Sumatrastrasse 25, Zürich"))
        XCTAssertEqual(maps.flatMap { URLComponents(url: $0, resolvingAgainstBaseURL: false)?.queryItems?.first?.value }, "Sumatrastrasse 25, Zürich")
    }

    // MARK: Notes

    func testNotesLoseAProvidersHTMLAndKeepTheirLinks() {
        let notes = CalendarEventDetails.notes("Agenda:<br>1. Plan<br/><br><br><br>Doc: <a href=\"https://docs.example.test/a\">https://docs.example.test/a</a> &amp; <a href=\"https://x.example.test\">notes</a>")
        XCTAssertEqual(notes, "Agenda:\n1. Plan\n\nDoc: https://docs.example.test/a & notes (https://x.example.test)")
        XCTAssertEqual(CalendarEventDetails.notes("  2 < 3 and plain  "), "2 < 3 and plain", "plain text stays as it is")
        let linked = CalendarEventDetails.linked("Doc: https://docs.example.test/a")
        XCTAssertEqual(linked.runs.compactMap(\.link), [URL(string: "https://docs.example.test/a")!])
    }

    func testLongNotesFold() {
        XCTAssertFalse(CalendarEventDetails.notesFold("One line"))
        XCTAssertTrue(CalendarEventDetails.notesFold("1\n2\n3\n4\n5"))
        XCTAssertTrue(CalendarEventDetails.notesFold(String(repeating: "word ", count: 60)))
    }

    // MARK: Actions

    func testTheButtonsAreTheOnesThatCanAct() {
        let all = event(providerLink: "https://www.google.com/calendar/event?eid=1", threadID: "t", editable: true)
        XCTAssertEqual(
            CalendarEventDetails.actions(all, canEdit: true, opensEmail: true, opensThread: true, goesBack: true).map(\.title),
            ["Edit", "Open in Google Calendar", "Open email", "Back to thread"], "one email button")
        XCTAssertEqual(CalendarEventDetails.actions(all, canEdit: true, opensEmail: false, opensThread: true, goesBack: false).last, .showThread)
        XCTAssertEqual(CalendarEventDetails.Action.edit.accessibilityLabel, "Edit event")
        XCTAssertEqual(CalendarEventDetails.actions(event(), canEdit: true, opensEmail: false, opensThread: true, goesBack: false), [],
                       "not editable, no page, no thread")
        let cancelled = event(editable: true, cancelled: true)
        XCTAssertEqual(CalendarEventDetails.actions(cancelled, canEdit: true, opensEmail: false, opensThread: false, goesBack: false), [])
        XCTAssertEqual(CalendarEventDetails.actions(event(providerLink: "http://calendar.example.test/e"), canEdit: false, opensEmail: false,
                                                    opensThread: false, goesBack: false), [], "https only")
    }

    func testTheProviderIsNamed() {
        func title(_ link: String) -> String { CalendarEventDetails.providerTitle(URL(string: link)!) }
        XCTAssertEqual(title("https://www.google.com/calendar/event?eid=1"), "Open in Google Calendar")
        XCTAssertEqual(title("https://calendar.google.com/calendar/event?eid=1"), "Open in Google Calendar")
        XCTAssertEqual(title("https://outlook.office.com/calendar/item/1"), "Open in Outlook")
        XCTAssertEqual(title("https://www.icloud.com/calendar/"), "Open in iCloud")
        XCTAssertEqual(title("https://www.cloud.example.test/e/1"), "Open in cloud.example.test")
        XCTAssertEqual(title("https://google.com.evil.example/e"), "Open in google.com.evil.example", "a lookalike is named as it is")
    }
}
