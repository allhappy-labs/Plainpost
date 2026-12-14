import XCTest
import PlainpostNodeTransport
import PlainpostCalendarPresentation

final class CalendarMonthLayoutTests: XCTestCase {
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        calendar.firstWeekday = 2
        return calendar
    }

    private func event(_ id: String, _ start: String, _ end: String, allDay: Bool = false) -> CalendarTimedEvent {
        fixtureTimed(NodeCalendarEvent(id: id, connectionID: "connection", calendarID: "work", recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: id, location: "", notes: "", start: .init(kind: allDay ? .date : .dateTime, value: start, timezone: "Europe/Zurich"), end: .init(kind: allDay ? .date : .dateTime, value: end, timezone: "Europe/Zurich"), recurring: false, cancelled: false, attendeeAddress: "", response: .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false, disabledReason: "", threadID: "", messageID: "", providerLink: ""), calendar: zurich)
    }

    private func day(_ value: String) throws -> Date {
        let parts = value.split(separator: "-").compactMap { Int($0) }
        return try XCTUnwrap(zurich.date(from: DateComponents(year: parts[0], month: parts[1], day: parts[2], hour: 12)))
    }

    func testGridIsWholeWeeksAroundTheMonth() throws {
        let interval = try XCTUnwrap(CalendarMonthLayout.interval(containing: try day("2026-11-16"), calendar: zurich))
        XCTAssertEqual(interval.start, zurich.startOfDay(for: try day("2026-10-26")), "the Monday of the week of November 1")
        XCTAssertEqual(interval.end, zurich.startOfDay(for: try day("2026-12-07")), "after the Sunday of the week of November 30")
        XCTAssertEqual(CalendarWeekLayout.dayCount(interval, calendar: zurich), 42)
        // March 2026 has the clocks go forward: still whole days.
        let march = try XCTUnwrap(CalendarMonthLayout.interval(containing: try day("2026-03-10"), calendar: zurich))
        XCTAssertEqual(CalendarWeekLayout.dayCount(march, calendar: zurich) % 7, 0)
    }

    func testWeeksLaneBarsThenTimedEventsByStart() throws {
        let interval = try XCTUnwrap(CalendarMonthLayout.interval(containing: try day("2026-11-16"), calendar: zurich))
        let weeks = CalendarMonthLayout.weeks(events: [
            event("leave", "2026-11-16", "2026-11-19", allDay: true),
            event("late", "2026-11-16T15:00:00+01:00", "2026-11-16T16:00:00+01:00"),
            event("early", "2026-11-16T09:00:00+01:00", "2026-11-16T10:00:00+01:00"),
            event("trip", "2026-11-17T18:00:00+01:00", "2026-11-18T10:00:00+01:00"),
            event("friday", "2026-11-20", "2026-11-21", allDay: true),
        ], interval: interval, calendar: zurich)
        XCTAssertEqual(weeks.count, 6)
        let week = try XCTUnwrap(weeks.first { $0.start == zurich.startOfDay(for: try day("2026-11-16")) })
        let byID = Dictionary(uniqueKeysWithValues: week.items.map { ($0.eventID, $0) })
        XCTAssertEqual(byID["leave"]?.lane, 0)
        XCTAssertEqual(byID["leave"]?.span, 3)
        XCTAssertEqual(byID["friday"]?.lane, 0, "a bar on other days shares the lane")
        XCTAssertEqual(byID["trip"]?.isBar, true, "a timed event over two days is a bar")
        XCTAssertEqual(byID["trip"]?.span, 2)
        XCTAssertEqual(byID["trip"]?.lane, 1)
        XCTAssertEqual(byID["early"]?.lane, 1, "Monday's first timed event, under the leave")
        XCTAssertEqual(byID["late"]?.lane, 2)
        XCTAssertEqual(byID["early"]?.isBar, false)
    }

    func testVisibleGivesTheLastLaneToMoreOnlyWhereADayOverflows() throws {
        let items = [
            CalendarMonthLayout.Item(eventID: "bar", dayIndex: 0, span: 3, lane: 0, isBar: true, startMinute: 0),
            CalendarMonthLayout.Item(eventID: "a", dayIndex: 0, span: 1, lane: 1, isBar: false, startMinute: 60),
            CalendarMonthLayout.Item(eventID: "b", dayIndex: 0, span: 1, lane: 2, isBar: false, startMinute: 120),
            CalendarMonthLayout.Item(eventID: "c", dayIndex: 0, span: 1, lane: 3, isBar: false, startMinute: 180),
            CalendarMonthLayout.Item(eventID: "span", dayIndex: 1, span: 2, lane: 1, isBar: true, startMinute: 0),
            CalendarMonthLayout.Item(eventID: "d", dayIndex: 4, span: 1, lane: 2, isBar: false, startMinute: 0),
        ]
        let week = CalendarMonthLayout.Week(start: Date(), days: Array(repeating: Date(), count: 7), items: items)
        let (shown, more) = CalendarMonthLayout.visible(week, lanes: 3)
        XCTAssertEqual(shown.map(\.eventID), ["bar", "a", "span", "d"], "Monday keeps two lanes and gives the third to more; Friday's third lane fits")
        XCTAssertEqual(more, [2, 0, 0, 0, 0, 0, 0])
        XCTAssertEqual(CalendarMonthLayout.visible(week, lanes: 4).more, [0, 0, 0, 0, 0, 0, 0])
        XCTAssertEqual(CalendarMonthLayout.visible(week, lanes: 1).more, [4, 2, 2, 0, 1, 0, 0], "a bar hides wherever one of its days overflows, and counts on each of its days")
    }
}
