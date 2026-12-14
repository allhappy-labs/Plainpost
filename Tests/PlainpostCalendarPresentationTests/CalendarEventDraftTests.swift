import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import XCTest

final class CalendarEventDraftTests: XCTestCase {
    private let zone = "Europe/Zurich"
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: zone)!
        return calendar
    }
    private func date(_ month: Int, _ day: Int, _ hour: Int = 9, _ minute: Int = 0) -> Date {
        zurich.date(from: DateComponents(year: 2026, month: month, day: day, hour: hour, minute: minute))!
    }
    private func prefill(subject: String = "Hello", participants: [String], own: Set<String> = []) -> CalendarEventDraft {
        CalendarEventDraft.fromConversation(
            subject: subject, participants: participants, ownAddresses: own,
            messageID: "<m@x>", accountID: "acc", now: date(9, 14, 10, 5), timezoneID: zone
        )
    }
    private func draft(_ change: (inout CalendarEventDraft) -> Void = { _ in }) -> CalendarEventDraft {
        var draft = CalendarEventDraft(title: "Plan", start: date(9, 14), end: date(9, 14, 9, 30), timezoneID: zone, calendarID: "cal")
        change(&draft)
        return draft
    }
    private let calendar = NodeCalendarCollection(id: "cal", name: "Work", color: "", timezone: "Europe/Zurich", writable: true, scheduling: true)

    /// Ending at midnight, or a one-day all-day event, is still one day; past midnight isn't.
    func testSpansDaysTreatsEndsAsExclusive() {
        XCTAssertFalse(draft().spansDays)
        XCTAssertFalse(draft { $0.start = date(9, 14, 23, 30); $0.end = date(9, 15, 0, 0) }.spansDays)
        XCTAssertTrue(draft { $0.start = date(9, 14, 23, 30); $0.end = date(9, 15, 0, 30) }.spansDays)
        XCTAssertFalse(draft { $0.isAllDay = true; $0.start = date(9, 14, 0); $0.end = date(9, 15, 0) }.spansDays)
        XCTAssertTrue(draft { $0.isAllDay = true; $0.start = date(9, 14, 0); $0.end = date(9, 16, 0) }.spansDays)
    }

    func testConversationPrefillExcludesEveryOwnAddressAndDedupes() {
        let result = prefill(
            participants: ["Anna <Anna@X.com>", "me@work.com", "ME@WORK.COM", "anna@x.com", "bob@y.com", "Me Too <alias@home.org>", "BOB@y.com", "undisclosed-recipients:;"],
            own: ["Me@Work.com", "ALIAS@home.org"]
        )
        XCTAssertEqual(result.guests, ["anna@x.com", "bob@y.com"])
    }

    func testConversationPrefillCapsAtFifty() {
        let result = prefill(participants: (0..<70).map { "p\($0)@x.com" })
        XCTAssertEqual(result.guests.count, 50)
        XCTAssertEqual(result.guests.first, "p0@x.com")
        XCTAssertEqual(result.guests.last, "p49@x.com")
    }

    func testConversationTitleDropsReplyAndForwardPrefixes() {
        for (subject, title) in [
            ("Re: Budget", "Budget"), ("RE: FWD: fw: Budget", "Budget"), ("AW: WG: Budget", "Budget"),
            ("Re[2]: Budget", "Budget"), ("  Budget Re: review ", "Budget Re: review"), ("Regarding: Budget", "Regarding: Budget"),
            ("Re:", ""),
        ] {
            XCTAssertEqual(prefill(subject: subject, participants: []).title, title, subject)
        }
    }

    func testConversationNotesStayEmpty() {
        let result = prefill(subject: "Re: Budget", participants: ["a@x.com"])
        XCTAssertEqual(result.notes, "")
        XCTAssertEqual(result.location, "")
        XCTAssertEqual(result.sourceEmail, CalendarEventSourceEmail(messageID: "<m@x>", accountID: "acc", subject: "Re: Budget"))
        XCTAssertEqual(result.start, date(9, 14, 10, 30))
        XCTAssertEqual(result.end, date(9, 14, 11, 0))
    }



    func testMeetOnlyWhenCalendarAllowsIt() {
        var meetCalendar = calendar
        meetCalendar.meet = true
        XCTAssertEqual(CalendarEventDraft.meetingChoices(for: meetCalendar), [.none, .googleMeet, .zoom])
        XCTAssertEqual(CalendarEventDraft.meetingChoices(for: calendar), [.none, .zoom])
        XCTAssertEqual(CalendarEventDraft.meetingChoices(for: nil), [.none, .zoom])

        var moved = draft { $0.meeting = .googleMeet }
        moved.choose(calendar: calendar)
        XCTAssertEqual(moved.meeting, .none, "not offered on the chosen calendar")
        var kept = draft { $0.meeting = .zoom }
        kept.choose(calendar: calendar)
        XCTAssertEqual(kept.meeting, .zoom)
    }

    func testRepeatChoiceTitles() {
        // 2026-10-29 is a Thursday.
        let choices = draft { $0.start = date(10, 29); $0.end = date(10, 29, 10) }.repeatChoices(calendar: zurich)
        XCTAssertEqual(choices.map(\.0), [.none, .daily, .weekdays, .weekly, .monthly, .yearly])
        XCTAssertEqual(choices.map(\.1), [
            "Does not repeat", "Every day", "Every weekday", "Every week on Thursday", "Every month on day 29", "Every year",
        ])
        // The draft's zone decides the day, not the calendar handed in.
        var tokyo = Calendar(identifier: .gregorian)
        tokyo.timeZone = TimeZone(identifier: "Asia/Tokyo")!
        let late = draft { $0.start = date(10, 29, 23); $0.end = date(10, 29, 23, 30) }
        XCTAssertEqual(late.repeatChoices(calendar: tokyo)[3].1, "Every week on Thursday")
    }



    func testDefaultCalendarOrder() {
        func collection(_ id: String, name: String = "Team", writable: Bool = true) -> NodeCalendarCollection {
            NodeCalendarCollection(id: id, name: name, color: "", timezone: zone, writable: writable, scheduling: true)
        }
        func connection(_ id: String, _ kind: NodeCalendarProviderKind, enabled: Bool = true, _ calendars: [NodeCalendarCollection]) -> NodeCalendarConnection {
            NodeCalendarConnection(id: id, generation: 1, kind: kind, sendingMailbox: "", attendeeAddress: "me@x.com", delivery: .google, enabled: enabled, calendars: calendars)
        }
        let dav = connection("d", .caldav, [collection("dav")])
        let google = connection("g", .google, [collection("team"), collection("primary", name: "ME@x.com")])
        XCTAssertEqual(CalendarDefaultCalendar.choose(lastUsed: "dav", connections: [google, dav])?.id, "dav", "last used first")
        XCTAssertEqual(CalendarDefaultCalendar.choose(lastUsed: "gone", connections: [dav, google])?.id, "primary", "then the Google primary")
        XCTAssertEqual(CalendarDefaultCalendar.choose(lastUsed: nil, connections: [dav, connection("g", .google, [collection("team")])])?.id, "dav", "then the first writable")
        XCTAssertEqual(CalendarDefaultCalendar.choose(lastUsed: "off", connections: [connection("x", .google, enabled: false, [collection("off")]), dav])?.id, "dav", "not a disabled connection's")
        XCTAssertEqual(CalendarDefaultCalendar.choose(lastUsed: "ro", connections: [connection("x", .google, [collection("ro", writable: false), collection("primary", name: "me@x.com", writable: false)]), dav])?.id, "dav", "never read-only")
        XCTAssertNil(CalendarDefaultCalendar.choose(lastUsed: nil, connections: []))
        XCTAssertEqual(CalendarDefaultCalendar.choose(chosen: "team", lastUsed: "dav", connections: [google, dav])?.id, "team", "the default chosen in Settings wins over the last used")
        XCTAssertEqual(CalendarDefaultCalendar.choose(chosen: "gone", lastUsed: "dav", connections: [google, dav])?.id, "dav", "a chosen calendar that's gone falls back")
    }


    func testMovingTheStartKeepsTheLength() {
        var value = CalendarEventDraft(start: Date(timeIntervalSince1970: 1000), end: Date(timeIntervalSince1970: 1900), timezoneID: "Europe/Zurich")
        value.moveStart(to: Date(timeIntervalSince1970: 5000))
        XCTAssertEqual(value.end, Date(timeIntervalSince1970: 5900))
    }

    func testAllDayCoversTheDayInTheDraftsZoneAndComesBack() throws {
        var zurich = Calendar(identifier: .gregorian)
        zurich.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        let start = try XCTUnwrap(zurich.date(from: DateComponents(year: 2026, month: 10, day: 25, hour: 14, minute: 30)))
        var value = CalendarEventDraft(start: start, end: start.addingTimeInterval(1800), timezoneID: "Europe/Zurich")
        value.setAllDay(true)
        XCTAssertTrue(value.isAllDay)
        XCTAssertEqual(value.start, zurich.startOfDay(for: start))
        XCTAssertEqual(value.end.timeIntervalSince(value.start), 25 * 3600, "the DST day is 25 hours long")
        value.setAllDay(false, restoring: (hour: 14, minute: 30))
        XCTAssertEqual(value.start, start)
        XCTAssertEqual(value.end, start.addingTimeInterval(1800))
    }


    func testGuestValidatorMatchesNetMail() {
        for bad in ["weird..dots@x.com", ".a@x.com", "a.@x.com", "a@x..com", "a@.x.com", "a b@x.com", "a@x", "@x.com"] {
            XCTAssertFalse(CalendarEventDraft.isValidGuest(bad), bad)
        }
        for good in ["a.b+tag@x.co.uk", "o'neil@x.com", "A@X.com"] {
            XCTAssertTrue(CalendarEventDraft.isValidGuest(good), good)
        }
        let prefill = CalendarEventDraft.fromConversation(
            subject: "Hi", participants: ["weird..dots@x.com", "ok@x.com"], ownAddresses: [], messageID: "<m>", accountID: "a",
            now: Date(timeIntervalSince1970: 1_800_000_000), timezoneID: "Europe/Zurich")
        XCTAssertEqual(prefill.guests, ["ok@x.com"], "one bad participant can't fail the create")
    }

    func testConversationTitleDropsControlCharacters() {
        XCTAssertEqual(CalendarEventDraft.title(fromSubject: "Re: Budget\r\n\tfor\u{0007} Q3"), "Budget for Q3")
    }

    func testEveryWeekdayIsNotOfferedOnAWeekend() {
        // 2026-10-31 is a Saturday.
        let saturday = draft { $0.start = date(10, 31); $0.end = date(10, 31, 10) }
        XCTAssertFalse(saturday.repeatChoices(calendar: zurich).map(\.0).contains(.weekdays))
        var moved = draft { $0.start = date(10, 29); $0.end = date(10, 29, 10); $0.repeat = .weekdays }
        moved.moveStart(to: date(10, 31))
        XCTAssertEqual(moved.repeat, .none, "moving onto a weekend drops a choice it doesn't offer")
    }
}
