import Foundation
import PlainpostNodeTransport
@testable import PlainpostCalendarPresentation
import XCTest

final class CalendarDayLayoutTests: XCTestCase {
    private func calendar(_ zone: String) -> Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: zone)!
        calendar.locale = Locale(identifier: "en_US_POSIX")
        return calendar
    }

    private func date(_ text: String) -> Date { ISO8601DateFormatter().date(from: text)! }

    /// Resolved in Kyiv, every test's zone.
    private func event(_ id: String, _ start: String, _ end: String, allDay: Bool = false) -> CalendarTimedEvent {
        fixtureTimed(NodeCalendarEvent(
            id: id, connectionID: "c", calendarID: "work", recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: id, location: "", notes: "",
            start: .init(kind: allDay ? .date : .dateTime, value: start, timezone: ""), end: .init(kind: allDay ? .date : .dateTime, value: end, timezone: ""),
            recurring: false, cancelled: false, attendeeAddress: "", response: .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false,
            disabledReason: "", threadID: "", messageID: "", providerLink: ""
        ), calendar: calendar("Europe/Kyiv"))
    }

    func testAgendaGroupsAllDayAndTimed() {
        let calendar = calendar("Europe/Kyiv")
        let from = date("2026-11-02T00:00:00+02:00"), to = date("2026-11-05T00:00:00+02:00")
        let days = CalendarDayLayout.agenda(events: [
            event("late", "2026-11-02T15:00:00+02:00", "2026-11-02T16:00:00+02:00"),
            event("early", "2026-11-02T09:00:00+02:00", "2026-11-02T09:30:00+02:00"),
            event("trip", "2026-11-02", "2026-11-04", allDay: true),
            event("night", "2026-11-04T23:00:00+02:00", "2026-11-05T01:00:00+02:00"),
            event("outside", "2026-11-06T09:00:00+02:00", "2026-11-06T10:00:00+02:00"),
        ], from: from, to: to, calendar: calendar)

        XCTAssertEqual(days.map(\.day), [
            date("2026-11-02T00:00:00+02:00"), date("2026-11-03T00:00:00+02:00"), date("2026-11-04T00:00:00+02:00"),
        ], "a day with nothing on it isn't listed, and the event outside the range is left out")
        XCTAssertEqual(days[0].allDay.map(\.id), ["trip"])
        XCTAssertEqual(days[0].timed.map(\.id), ["early", "late"], "timed events by start")
        XCTAssertEqual(days[1].allDay.map(\.id), ["trip"], "an all-day event on each day it covers")
        XCTAssertEqual(days[1].timed, [])
        XCTAssertEqual(days[2].allDay, [], "the all-day end is exclusive")
        XCTAssertEqual(days[2].timed.map(\.id), ["night"])
    }

    func testAgendaShowsAnEventStillRunningOnItsLastDay() {
        let calendar = calendar("Europe/Kyiv")
        let days = CalendarDayLayout.agenda(
            events: [event("night", "2026-11-01T23:00:00+02:00", "2026-11-02T01:00:00+02:00")],
            from: date("2026-11-02T00:00:00+02:00"), to: date("2026-11-03T00:00:00+02:00"), calendar: calendar
        )
        XCTAssertEqual(days.map(\.timed.first?.id), ["night"])
    }

    func testDSTDayHasRightHours() {
        let kyiv = calendar("Europe/Kyiv")
        let spring = date("2026-03-29T12:00:00+03:00")
        XCTAssertEqual(CalendarDayLayout.hours(of: spring, calendar: kyiv).count, 23, "clocks go forward")
        XCTAssertEqual(
            CalendarDayLayout.hours(of: spring, calendar: kyiv).prefix(5).map { kyiv.component(.hour, from: $0.date) }, [0, 1, 2, 4, 5],
            "03:00 doesn't exist that day"
        )
        let autumn = date("2026-10-25T12:00:00+02:00")
        XCTAssertEqual(CalendarDayLayout.hours(of: autumn, calendar: kyiv).count, 25, "clocks go back")
        XCTAssertEqual(
            CalendarDayLayout.hours(of: autumn, calendar: kyiv).prefix(6).map { kyiv.component(.hour, from: $0.date) }, [0, 1, 2, 3, 3, 4],
            "03:00 happens twice"
        )
        XCTAssertEqual(CalendarDayLayout.hours(of: date("2026-11-02T12:00:00+02:00"), calendar: kyiv).count, 24)
        XCTAssertEqual(CalendarDayLayout.hours(of: autumn, calendar: kyiv)[4].minute, 240, "rows are an hour apart in real time")
    }

    func testDayPlacementsAreInRealTimeOnADSTDay() {
        let kyiv = calendar("Europe/Kyiv")
        let spring = date("2026-03-29T12:00:00+03:00")
        let placements = CalendarDayLayout.placements(
            events: [event("after", "2026-03-29T05:00:00+03:00", "2026-03-29T06:00:00+03:00")], day: spring, calendar: kyiv
        )
        XCTAssertEqual(placements.first?.startMinute, 240, "05:00 is the fifth row's worth down, not 300 minutes: 03:00 never happened")
        XCTAssertEqual(placements.first?.endMinute, 300)
    }

    func testDayPlacementsShareColumnsAndClipToTheDay() {
        let kyiv = calendar("Europe/Kyiv")
        let placements = CalendarDayLayout.placements(events: [
            event("a", "2026-11-02T09:00:00+02:00", "2026-11-02T10:00:00+02:00"),
            event("b", "2026-11-02T09:30:00+02:00", "2026-11-02T10:30:00+02:00"),
            event("c", "2026-11-02T23:00:00+02:00", "2026-11-03T01:00:00+02:00"),
            event("next", "2026-11-03T09:00:00+02:00", "2026-11-03T10:00:00+02:00"),
            event("trip", "2026-11-02", "2026-11-03", allDay: true),
        ], day: date("2026-11-02T12:00:00+02:00"), calendar: kyiv)
        let byID = Dictionary(uniqueKeysWithValues: placements.map { ($0.eventID, $0) })
        XCTAssertEqual(Set(byID.keys), ["a", "b", "c", "trip"])
        XCTAssertEqual(byID["a"]?.columnCount, 2)
        XCTAssertEqual(byID["b"]?.columnIndex, 1)
        XCTAssertEqual(byID["c"]?.endMinute, 1440, "clipped at midnight")
        XCTAssertEqual(byID["trip"]?.allDaySpan, 1)
    }

    func testSlotTapIsThirtyMinutesAtTheHalfHourUnderIt() {
        let kyiv = calendar("Europe/Kyiv")
        let slot = CalendarDayLayout.slot(atMinute: 9 * 60 + 41, day: date("2026-11-02T12:00:00+02:00"), calendar: kyiv)
        XCTAssertEqual(slot.start, date("2026-11-02T09:30:00+02:00"))
        XCTAssertEqual(slot.end, date("2026-11-02T10:00:00+02:00"))
        XCTAssertFalse(slot.isAllDay)
        let spring = CalendarDayLayout.slot(atMinute: 241, day: date("2026-03-29T12:00:00+03:00"), calendar: kyiv)
        XCTAssertEqual(spring.start, date("2026-03-29T05:00:00+03:00"), "the row reads 05:00 on the day 03:00 doesn't exist")
    }
}
