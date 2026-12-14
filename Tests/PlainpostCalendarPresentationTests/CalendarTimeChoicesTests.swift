import PlainpostCalendarPresentation
import XCTest

final class CalendarTimeChoicesTests: XCTestCase {
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }
    private func time(_ hour: Int, _ minute: Int, day: Int = 6) -> Date {
        zurich.date(from: DateComponents(year: 2026, month: 11, day: day, hour: hour, minute: minute))!
    }

    /// The start menu opens two hours before the start and runs to the day's end.
    func testStartsBeginNearTheCurrentStart() {
        let onGrid = CalendarTimeChoices.starts(current: time(14, 0), calendar: zurich)
        XCTAssertEqual(onGrid.first, time(12, 0))
        XCTAssertEqual(onGrid.last, time(23, 45))
        XCTAssertEqual(onGrid.count, 48)
        let offGrid = CalendarTimeChoices.starts(current: time(14, 10), calendar: zurich)
        XCTAssertEqual(offGrid.first, time(12, 0))
        XCTAssertTrue(offGrid.contains(time(14, 10)))
        XCTAssertEqual(offGrid, offGrid.sorted())
        XCTAssertEqual(CalendarTimeChoices.starts(current: time(1, 0), calendar: zurich).first, time(0, 0), "not before its day")
    }

    func testEndsRunTwelveHoursPastTheStart() {
        let ends = CalendarTimeChoices.ends(after: time(23, 30), current: time(0, 0, day: 7))
        XCTAssertEqual(ends.first, time(23, 45))
        XCTAssertEqual(ends.last, time(11, 30, day: 7))
        XCTAssertTrue(ends.contains(time(0, 0, day: 7)))
    }

    func testDurationTitles() {
        XCTAssertEqual(CalendarTimeChoices.durationTitle(from: time(14, 0), to: time(14, 15)), "15 min")
        XCTAssertEqual(CalendarTimeChoices.durationTitle(from: time(14, 0), to: time(15, 0)), "1 hr")
        XCTAssertEqual(CalendarTimeChoices.durationTitle(from: time(14, 0), to: time(15, 30)), "1 hr 30 min")
        XCTAssertEqual(CalendarTimeChoices.durationTitle(from: time(14, 0), to: time(16, 0)), "2 hrs")
        XCTAssertEqual(CalendarTimeChoices.durationTitle(from: time(14, 0), to: time(17, 15)), "3 hrs 15 min")
    }
}
