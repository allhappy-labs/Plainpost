#if os(macOS)
import PlainpostCalendarPresentation
import XCTest
@testable import PlainpostUI

final class CalendarSlotGestureTests: XCTestCase {
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }
    private var monday: Date { zurich.date(from: DateComponents(year: 2026, month: 10, day: 26))! }
    private var geometry: CalendarGridGeometry {
        CalendarGridGeometry(
            gutter: 58, columnWidth: 100, hourHeight: 60,
            days: (0..<7).map { zurich.date(byAdding: .day, value: $0, to: monday)! }, calendar: zurich
        )
    }
    private func at(_ day: Int, _ hour: Int, _ minute: Int = 0) -> Date {
        zurich.date(byAdding: .day, value: day, to: monday)!.addingTimeInterval(TimeInterval(hour * 3600 + minute * 60))
    }

    func testClickAtPointMapsToSlot() throws {
        // Wednesday, 9:37 is the 9:30 slot.
        let slot = try XCTUnwrap(geometry.click(at: CGPoint(x: 58 + 250, y: 9 * 60 + 37)))
        XCTAssertEqual(slot.start, at(2, 9, 30))
        XCTAssertEqual(slot.end, at(2, 10))
        XCTAssertFalse(slot.isAllDay)
        XCTAssertNil(geometry.click(at: CGPoint(x: 20, y: 100)), "the hour labels aren't a slot")
    }

    func testDragAcrossRowsMapsToRange() throws {
        let down = try XCTUnwrap(geometry.drag(from: CGPoint(x: 58 + 10, y: 9 * 60 + 5), to: CGPoint(x: 58 + 10, y: 10 * 60 + 20)))
        XCTAssertEqual(down.start, at(0, 9))
        XCTAssertEqual(down.end, at(0, 10, 30))
        let up = try XCTUnwrap(geometry.drag(from: CGPoint(x: 58 + 10, y: 10 * 60 + 20), to: CGPoint(x: 58 + 10, y: 9 * 60 + 5)))
        XCTAssertEqual(up, down, "upward swaps the ends")
        let sideways = try XCTUnwrap(geometry.drag(from: CGPoint(x: 58 + 10, y: 540), to: CGPoint(x: 58 + 350, y: 600)))
        XCTAssertEqual(sideways.end, at(0, 10), "stays in the day it started on")
    }

    func testAllDayRowClickMakesAllDaySlot() throws {
        let row = CalendarGridGeometry(gutter: 0, columnWidth: 100, hourHeight: 60, days: geometry.days, calendar: zurich)
        let click = try XCTUnwrap(row.allDay(fromX: 150, toX: 150))
        XCTAssertTrue(click.isAllDay)
        XCTAssertEqual(click.start, at(1, 0))
        XCTAssertEqual(click.end, at(2, 0))
        let drag = try XCTUnwrap(row.allDay(fromX: 350, toX: 150))
        XCTAssertEqual(drag.start, at(1, 0))
        XCTAssertEqual(drag.end, at(4, 0))
    }

    func testFramesFollowTheSlot() throws {
        let slot = CalendarSlot(start: at(2, 9, 30), end: at(2, 10, 30), isAllDay: false)
        let frame = try XCTUnwrap(geometry.frame(of: slot))
        XCTAssertEqual(frame.minX, 58 + 200 + 3)
        XCTAssertEqual(frame.minY, 570)
        XCTAssertEqual(frame.height, 58)
        XCTAssertNil(geometry.frame(of: CalendarSlot(start: at(9, 9), end: at(9, 10), isAllDay: false)), "another week")
    }
}
#endif
