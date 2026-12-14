import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import XCTest
@testable import PlainpostUI

/// The event form's words, shared by the Mac's popover and the iPhone's sheet.
final class CalendarEventFormPresenterTests: XCTestCase {
    private let presenter = CalendarEventFormPresenter(timezoneID: "Europe/Zurich")

    func testZoneFallsBackToTheDevicesAndIsNamedOnlyWhenItDiffers() {
        XCTAssertEqual(CalendarEventFormPresenter(timezoneID: "not/a zone").zone, .current)
        XCTAssertEqual(presenter.calendar.timeZone.identifier, "Europe/Zurich")
        XCTAssertNil(presenter.zoneCaption(current: TimeZone(identifier: "Europe/Zurich")!))
        XCTAssertEqual(
            CalendarEventFormPresenter(timezoneID: "America/New_York").zoneCaption(current: TimeZone(identifier: "Europe/Zurich")!),
            "America/New York")
    }

    func testAllDayEndIsExclusiveAndTheFormShowsTheLastDay() throws {
        let end = try XCTUnwrap(presenter.calendar.date(from: DateComponents(year: 2026, month: 11, day: 9)))
        let last = presenter.lastDay(forEnd: end)
        XCTAssertEqual(presenter.calendar.component(.day, from: last), 8)
        XCTAssertEqual(presenter.end(forLastDay: last.addingTimeInterval(3_600 * 5)), end, "any time on the last day ends the next midnight")
    }

    func testDayTitleNamesTheYearOnlyWhenItIsntThisOne() throws {
        let now = try XCTUnwrap(presenter.calendar.date(from: DateComponents(year: 2026, month: 6, day: 1)))
        let thisYear = try XCTUnwrap(presenter.calendar.date(from: DateComponents(year: 2026, month: 11, day: 6)))
        let nextYear = try XCTUnwrap(presenter.calendar.date(from: DateComponents(year: 2027, month: 1, day: 6)))
        XCTAssertFalse(presenter.dayTitle(thisYear, now: now).contains("2026"))
        XCTAssertTrue(presenter.dayTitle(nextYear, now: now).contains("2027"))
    }

    func testTimedStartKeepsTheHourAndMinute() throws {
        let date = try XCTUnwrap(presenter.calendar.date(from: DateComponents(year: 2026, month: 11, day: 6, hour: 14, minute: 45)))
        XCTAssertEqual(presenter.timedStart(of: date).hour, 14)
        XCTAssertEqual(presenter.timedStart(of: date).minute, 45)
    }

    func testMeetingLineAndEmailChip() {
        XCTAssertEqual(CalendarEventFormPresenter.meetingDetail(.googleMeet, zoomLink: ""), "Link added when saved")
        XCTAssertEqual(CalendarEventFormPresenter.meetingDetail(.zoom, zoomLink: "https://us02web.zoom.us/j/1"), "us02web.zoom.us", "where the link goes")
        XCTAssertEqual(CalendarEventFormPresenter.meetingDetail(.zoom, zoomLink: "https://www.whereby.com/sam"), "whereby.com")
        XCTAssertNil(CalendarEventFormPresenter.meetingDetail(.none, zoomLink: "x"))
        XCTAssertEqual(CalendarEventFormPresenter.emailChipTitle(CalendarEventSourceEmail(messageID: "<m>", accountID: "a", subject: "")), "Email")
        XCTAssertEqual(CalendarEventFormPresenter.emailChipTitle(CalendarEventSourceEmail(messageID: "<m>", accountID: "a", subject: "Budget")), "Budget")
    }

    func testSummaryReadsTheTimesInWords() throws {
        let start = try XCTUnwrap(presenter.calendar.date(from: DateComponents(year: 2026, month: 11, day: 6, hour: 9)))
        let timed = CalendarEventDraft(start: start, end: start.addingTimeInterval(1_800), timezoneID: "Europe/Zurich")
        XCTAssertTrue(presenter.summary(timed).contains(" – "))
        var allDay = timed
        allDay.setAllDay(true, restoring: nil)
        XCTAssertTrue(presenter.summary(allDay).hasPrefix("All day, "))
    }

    func testCalendarMenuGroupsByAccountInTheOrderTheyCome() {
        let google = NodeCalendarConnection(id: "g", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "", delivery: .google, enabled: true)
        let dav = NodeCalendarConnection(id: "d", generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "me@x.example", delivery: .email, enabled: true)
        func collection(_ id: String) -> NodeCalendarCollection {
            NodeCalendarCollection(id: id, name: id, color: "", timezone: "UTC", writable: true, scheduling: false)
        }
        let groups = CalendarEventFormPresenter.calendarGroups([
            CalendarEventCalendarChoice(connection: dav, collection: collection("home")),
            CalendarEventCalendarChoice(connection: google, collection: collection("work")),
            CalendarEventCalendarChoice(connection: dav, collection: collection("family")),
        ])
        XCTAssertEqual(groups.map(\.title), ["me@x.example", "Google Calendar"])
        XCTAssertEqual(groups.first?.choices.map(\.collection.id), ["home", "family"])
    }
}
