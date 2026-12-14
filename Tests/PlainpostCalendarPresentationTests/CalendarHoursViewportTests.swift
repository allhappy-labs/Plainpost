import Foundation
import XCTest
@testable import PlainpostCalendarPresentation

final class CalendarHoursViewportTests: XCTestCase {
    private func calendar(_ zone: String) -> Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: zone)!
        return calendar
    }

    private func instant(_ iso: String) -> Date { ISO8601DateFormatter().date(from: iso)! }

    func testTheViewportSaysWhereNowLies() {
        // 08:00 to 20:00 on screen, a day of 60 pt hours.
        let viewport = CalendarHoursViewport(top: 480, height: 720, contentHeight: 1440)
        XCTAssertEqual(viewport.nowDirection(nowY: 107), .above, "01:47 is above")
        XCTAssertEqual(viewport.nowDirection(nowY: 1320), .below, "22:00 is below")
        XCTAssertNil(viewport.nowDirection(nowY: 600), "10:00 shows")
        XCTAssertNil(CalendarHoursViewport().nowDirection(nowY: 107), "not laid out yet")
        // 19:57's pill (8 pt either side) would be cut by the bottom edge: the chip takes over.
        XCTAssertEqual(viewport.nowDirection(nowY: 1197, clearance: 8), .below)
        XCTAssertNil(viewport.nowDirection(nowY: 1190, clearance: 8))
        XCTAssertEqual(viewport.nowDirection(nowY: 484, clearance: 8), .above)
    }

    func testHoursOpenOnNowWhenTodayShowsElseTheWorkingDay() {
        XCTAssertEqual(CalendarHoursOpening.target(showsToday: true), .now)
        XCTAssertEqual(CalendarHoursOpening.target(showsToday: false), .hour(8))
        XCTAssertEqual(CalendarHoursOpening.nowFraction, 1.0 / 3.0, accuracy: 0.001)
    }

    func testFadesShowOnlyWhereMoreHoursLie() {
        let middle = CalendarHoursViewport(top: 480, height: 720, contentHeight: 1440)
        XCTAssertTrue(middle.hasMoreAbove)
        XCTAssertTrue(middle.hasMoreBelow)
        let top = CalendarHoursViewport(top: 0, height: 720, contentHeight: 1440)
        XCTAssertFalse(top.hasMoreAbove)
        let bottom = CalendarHoursViewport(top: 720, height: 720, contentHeight: 1440)
        XCTAssertFalse(bottom.hasMoreBelow)
    }

    func testARequestedHourWinsOverNowAndTheWorkdayStart() {
        XCTAssertEqual(CalendarHoursOpening.target(showsToday: true, requestedHour: 10), .hour(9),
                       "Show in calendar opens on the event, not on now")
        XCTAssertEqual(CalendarHoursOpening.target(showsToday: false, requestedHour: 0), .hour(0))
        XCTAssertEqual(CalendarHoursOpening.target(showsToday: true, requestedHour: nil), .now)
    }
}
