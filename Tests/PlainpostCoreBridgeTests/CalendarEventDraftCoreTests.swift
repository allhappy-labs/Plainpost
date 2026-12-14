import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import XCTest

/// The event editor's validation and wire create, through the core (P7-t1, decision 11: `ValidateCalendarDraft` over
/// core/calendar/admission), as both apps' forms ask it (`CalendarEventDraft.wireCreate(zoomLink:calendars:rules:)`).
/// calendar-draft-v1 pins the rules; these are the editor's own cases.
final class CalendarEventDraftCoreTests: CalendarCoreTestCase {
    private let zone = "Europe/Zurich"
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: zone)!
        return calendar
    }
    private func date(_ month: Int, _ day: Int, _ hour: Int = 9, _ minute: Int = 0) -> Date {
        zurich.date(from: DateComponents(year: 2026, month: month, day: day, hour: hour, minute: minute))!
    }
    private func draft(_ change: (inout CalendarEventDraft) -> Void = { _ in }) -> CalendarEventDraft {
        var draft = CalendarEventDraft(title: "Plan", start: date(9, 14), end: date(9, 14, 9, 30), timezoneID: zone, calendarID: "cal")
        change(&draft)
        return draft
    }
    private let calendar = NodeCalendarCollection(id: "cal", name: "Work", color: "", timezone: "Europe/Zurich", writable: true, scheduling: true)
    private let zoom = "https://acme.zoom.us/my/sam"

    func testMeetOnlyWhenTheCalendarAllowsIt() throws {
        var meetCalendar = calendar
        meetCalendar.meet = true
        let meet = draft { $0.meeting = .googleMeet }
        XCTAssertEqual(try meet.wireCreate(zoomLink: nil, calendars: [meetCalendar], rules: rules).conference, .googleMeet)
        XCTAssertThrowsError(try meet.wireCreate(zoomLink: nil, calendars: [calendar], rules: rules)) {
            XCTAssertEqual($0 as? CalendarEventDraftProblem, .meetUnavailable)
        }
    }

    func testZoomGoesToEmptyLocationAndFirstNotesLine() throws {
        let wire = try draft { $0.meeting = .zoom; $0.notes = "Agenda" }.wireCreate(zoomLink: zoom, calendars: [calendar], rules: rules)
        XCTAssertEqual(wire.location, zoom)
        XCTAssertEqual(wire.notes, "Join meeting: \(zoom)\nAgenda")
        XCTAssertEqual(wire.conference, .none)
        let bare = try draft { $0.meeting = .zoom }.wireCreate(zoomLink: zoom, calendars: [calendar], rules: rules)
        XCTAssertEqual(bare.notes, "Join meeting: \(zoom)")
    }
    func testZoomKeepsExistingLocation() throws {
        let wire = try draft { $0.meeting = .zoom; $0.location = "Room 4" }.wireCreate(zoomLink: zoom, calendars: [calendar], rules: rules)
        XCTAssertEqual(wire.location, "Room 4")
        XCTAssertTrue(wire.notes.hasPrefix("Join meeting: "))
    }
    func testValidationProblems() throws {
        XCTAssertNil(draft().validation(rules))
        XCTAssertEqual(draft { $0.title = "  \n" }.validation(rules), .missingTitle)
        XCTAssertEqual(draft { $0.title = String(repeating: "a", count: 1025) }.validation(rules), .tooLong("title"))
        XCTAssertNil(draft { $0.title = String(repeating: "a", count: 1024) }.validation(rules))
        XCTAssertEqual(draft { $0.end = $0.start }.validation(rules), .endBeforeStart)
        XCTAssertEqual(draft { $0.end = $0.start.addingTimeInterval(-60) }.validation(rules), .endBeforeStart)
        XCTAssertEqual(draft { $0.calendarID = "" }.validation(rules), .noCalendar)
        XCTAssertEqual(draft { $0.timezoneID = "Mars/Base" }.validation(rules), .invalidTimeZone)
        XCTAssertEqual(draft { $0.guests = ["a@x.com", "not an address"] }.validation(rules), .invalidGuest("not an address"))
        XCTAssertEqual(draft { $0.guests = (0..<51).map { "g\($0)@x.com" } }.validation(rules), .tooManyGuests)
        XCTAssertNil(draft { $0.guests = (0..<50).map { "g\($0)@x.com" } + ["G0@X.com"] }.validation(rules), "duplicates don't count")

        XCTAssertEqual(draft { $0.meeting = .zoom }.problem(zoomLink: nil, calendars: [calendar], rules: rules), .noZoomLink)
        XCTAssertEqual(draft { $0.meeting = .zoom }.problem(zoomLink: "ftp://example.com/j/1", calendars: [calendar], rules: rules), .noZoomLink)
        XCTAssertNil(draft { $0.meeting = .zoom }.problem(zoomLink: "https://meet.google.com/abc-defg-hij", calendars: [calendar], rules: rules), "any service's room")
        XCTAssertEqual(draft { $0.meeting = .googleMeet }.problem(zoomLink: nil, calendars: [calendar], rules: rules), .meetUnavailable)
        XCTAssertEqual(draft().problem(zoomLink: nil, calendars: [], rules: rules), .noCalendar)
        var readOnly = calendar
        readOnly.writable = false
        XCTAssertEqual(draft().problem(zoomLink: nil, calendars: [readOnly], rules: rules), .noCalendar)
        XCTAssertNil(draft().problem(zoomLink: nil, calendars: [calendar], rules: rules))
        let nearLimit = String(repeating: "a", count: 16_000)
        XCTAssertEqual(draft { $0.meeting = .zoom; $0.notes = nearLimit }.problem(zoomLink: zoom, calendars: [calendar], rules: rules), .tooLong("notes"))
    }
    func testWireCreateAllDayAndTimed() throws {
        let timed = try draft {
            $0.title = "  Plan \n"; $0.location = " Room "; $0.notes = "Notes"; $0.repeat = .weekly
            $0.guests = ["Anna <ANNA@x.com>", "anna@x.com", "bob@y.com"]
        }.wireCreate(zoomLink: nil, calendars: [calendar], rules: rules)
        XCTAssertEqual(timed, NodeCalendarCreate(
            calendarID: "cal", title: "Plan", location: "Room", notes: "Notes",
            start: .init(kind: .dateTime, value: "2026-09-14T09:00:00+02:00", timezone: zone),
            end: .init(kind: .dateTime, value: "2026-09-14T09:30:00+02:00", timezone: zone),
            repeat: .weekly, guests: ["anna@x.com", "bob@y.com"], conference: .none
        ))

        // The second 02:30 of the fold keeps its own offset: the wall time alone would mean both.
        let fold = date(10, 25, 2, 30)
        let second = fold.addingTimeInterval(3600)
        XCTAssertEqual(zurich.component(.hour, from: second), 2)
        let foldWire = try draft { $0.start = second; $0.end = second.addingTimeInterval(900) }.wireCreate(zoomLink: nil, calendars: [calendar], rules: rules)
        XCTAssertEqual(foldWire.start.value, "2026-10-25T02:30:00+01:00")

        let slot = CalendarSlot.allDay(from: date(10, 25), to: date(10, 26), calendar: zurich)
        var allDay = CalendarEventDraft.slot(slot, timezoneID: zone)
        allDay.title = "Trip"
        allDay.calendarID = "cal"
        let wire = try allDay.wireCreate(zoomLink: nil, calendars: [calendar], rules: rules)
        XCTAssertEqual(wire.start, .init(kind: .date, value: "2026-10-25", timezone: zone))
        XCTAssertEqual(wire.end, .init(kind: .date, value: "2026-10-27", timezone: zone), "exclusive end")
    }
    /// The Sync Node's own limits, so a save isn't refused after the form has closed.
    func testValidationFollowsTheSyncNodesLimits() {
        func draft(_ change: (inout CalendarEventDraft) -> Void) -> CalendarEventDraft {
            var value = CalendarEventDraft(
                title: "Lunch", start: Date(timeIntervalSince1970: 1_800_000_000), end: Date(timeIntervalSince1970: 1_800_001_800),
                timezoneID: "Europe/Zurich", calendarID: "work")
            change(&value)
            return value
        }
        XCTAssertNil(draft { $0.notes = String(repeating: "a", count: 16_000); $0.location = String(repeating: "b", count: 4096) }.validation(rules))
        XCTAssertEqual(draft { $0.notes = String(repeating: "a", count: 16_001) }.validation(rules), .tooLong("notes"))
        XCTAssertEqual(draft { $0.location = String(repeating: "b", count: 4097) }.validation(rules), .tooLong("location"))
        XCTAssertEqual(draft { $0.title = "a\tb" }.validation(rules), .invalidCharacters("title"))
        XCTAssertEqual(draft { $0.location = "a\nb" }.validation(rules), .invalidCharacters("location"))
        XCTAssertNil(draft { $0.notes = "line\nline\twith tab" }.validation(rules), "notes keep their lines")
        XCTAssertEqual(draft { $0.start = Date(timeIntervalSince1970: -86_400 * 400); $0.end = $0.start.addingTimeInterval(60) }.validation(rules), .dateOutOfRange)
        XCTAssertEqual(draft { $0.end = $0.start.addingTimeInterval(367 * 86_400) }.validation(rules), .dateOutOfRange)
    }
    /// A timed draft switched to all day has wall times inside one day: the Node needs a whole
    /// day with an exclusive end, whichever way the flag was set.
    func testAllDayWireIsAlwaysWholeDaysWithAnExclusiveEnd() throws {
        var zone = Calendar(identifier: .gregorian)
        zone.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        func at(_ day: Int, _ hour: Int) throws -> Date { try XCTUnwrap(zone.date(from: DateComponents(year: 2026, month: 10, day: day, hour: hour))) }
        let work = NodeCalendarCollection(id: "work", name: "Work", color: "", timezone: "Europe/Zurich", writable: true, scheduling: false)
        func wire(_ start: Date, _ end: Date) throws -> (String, String) {
            let value = CalendarEventDraft(title: "T", start: start, end: end, isAllDay: true, timezoneID: "Europe/Zurich", calendarID: "work")
            let create = try value.wireCreate(zoomLink: nil, calendars: [work], rules: rules)
            return (create.start.value, create.end.value)
        }
        XCTAssertTrue(try wire(at(20, 22), at(20, 23)) == ("2026-10-20", "2026-10-21"), "a timed event ending 23:00")
        XCTAssertTrue(try wire(at(20, 0), at(21, 0)) == ("2026-10-20", "2026-10-21"), "already exclusive")
        XCTAssertTrue(try wire(at(20, 0), at(20, 0)) == ("2026-10-20", "2026-10-21"), "empty becomes the day")
        XCTAssertTrue(try wire(at(20, 9), at(22, 9)) == ("2026-10-20", "2026-10-23"), "ends during the 22nd")
        let backwards = CalendarEventDraft(title: "T", start: try at(20, 0), end: try at(18, 0), isAllDay: true, timezoneID: "Europe/Zurich", calendarID: "work")
        XCTAssertEqual(backwards.validation(rules), .endBeforeStart)
    }
}

private extension CalendarEventDraft {
    /// The draft's own problems: what the core answers with a writable calendar of the draft's ID.
    func validation(_ rules: any CalendarRules) -> CalendarEventDraftProblem? {
        let chosen = NodeCalendarCollection(id: calendarID, name: "Work", color: "", timezone: timezoneID, writable: true, scheduling: true)
        return problem(zoomLink: nil, calendars: [chosen], rules: rules)
    }
}
