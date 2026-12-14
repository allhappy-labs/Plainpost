import PlainpostCalendarPresentation
import XCTest

final class CalendarSlotTests: XCTestCase {
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }

    private func day(_ year: Int, _ month: Int, _ day: Int, hour: Int = 12) -> Date {
        zurich.date(from: DateComponents(year: year, month: month, day: day, hour: hour))!
    }

    private func wall(_ date: Date) -> String {
        let parts = zurich.dateComponents([.month, .day, .hour, .minute], from: date)
        return String(format: "%02d-%02d %02d:%02d", parts.month!, parts.day!, parts.hour!, parts.minute!)
    }

    func testClickSnapsToQuarterHourAndLastsThirtyMinutes() {
        let slot = CalendarSlot.click(at: 9 * 60 + 7, day: day(2026, 9, 14), calendar: zurich)
        XCTAssertEqual(wall(slot.start), "09-14 09:00")
        XCTAssertEqual(wall(slot.end), "09-14 09:30")
        XCTAssertFalse(slot.isAllDay)
        let later = CalendarSlot.click(at: 9 * 60 + 15, day: day(2026, 9, 14), calendar: zurich)
        XCTAssertEqual(wall(later.start), "09-14 09:15", "a boundary belongs to the slot it starts")
        let last = CalendarSlot.click(at: 1440, day: day(2026, 9, 14), calendar: zurich)
        XCTAssertEqual(wall(last.start), "09-14 23:45", "the bottom edge is still the last slot")
        XCTAssertEqual(wall(last.end), "09-15 00:15")
    }

    func testDragUpwardSwapsEnds() {
        let date = day(2026, 9, 14)
        let down = CalendarSlot.drag(from: (date, 9 * 60), to: (date, 10 * 60 + 30), calendar: zurich)
        let up = CalendarSlot.drag(from: (date, 10 * 60 + 30), to: (date, 9 * 60), calendar: zurich)
        XCTAssertEqual(up, down)
        XCTAssertEqual(wall(up.start), "09-14 09:00")
        XCTAssertEqual(wall(up.end), "09-14 10:30")
    }

    func testDragCoversEveryTouchedSlot() {
        let date = day(2026, 9, 14)
        let slot = CalendarSlot.drag(from: (date, 9 * 60 + 7), to: (date, 10 * 60 + 2), calendar: zurich)
        XCTAssertEqual(wall(slot.start), "09-14 09:00")
        XCTAssertEqual(wall(slot.end), "09-14 10:15")
        let toMidnight = CalendarSlot.drag(from: (date, 23 * 60), to: (date, 1440), calendar: zurich)
        XCTAssertEqual(wall(toMidnight.end), "09-15 00:00")
    }

    func testDragMinimumFifteenMinutes() {
        let date = day(2026, 9, 14)
        let slot = CalendarSlot.drag(from: (date, 9 * 60), to: (date, 9 * 60), calendar: zurich)
        XCTAssertEqual(wall(slot.start), "09-14 09:00")
        XCTAssertEqual(wall(slot.end), "09-14 09:15")
    }

    func testDragOnDSTDaySnapsInWeekZone() {
        // Clocks go back at 03:00 on 2026-10-25: the day has 25 hours.
        let fall = day(2026, 10, 25)
        let fallSlot = CalendarSlot.drag(from: (fall, 60 + 30), to: (fall, 3 * 60 + 30), calendar: zurich)
        XCTAssertEqual(wall(fallSlot.start), "10-25 01:30")
        XCTAssertEqual(wall(fallSlot.end), "10-25 03:30")
        XCTAssertEqual(fallSlot.end.timeIntervalSince(fallSlot.start), 3 * 3600, "two wall hours, one of them twice")
        // Clocks go forward at 02:00 on 2026-03-29: the day has 23 hours.
        let spring = day(2026, 3, 29)
        let springSlot = CalendarSlot.drag(from: (spring, 60), to: (spring, 3 * 60 + 30), calendar: zurich)
        XCTAssertEqual(wall(springSlot.start), "03-29 01:00")
        XCTAssertEqual(wall(springSlot.end), "03-29 03:30")
        XCTAssertEqual(springSlot.end.timeIntervalSince(springSlot.start), 1.5 * 3600)
        // Inside the hour that doesn't exist, the slot moves past it and still has a length.
        let gap = CalendarSlot.drag(from: (spring, 2 * 60 + 30), to: (spring, 3 * 60), calendar: zurich)
        XCTAssertEqual(gap.end.timeIntervalSince(gap.start), 30 * 60, "the length dragged")
        XCTAssertEqual(zurich.component(.hour, from: gap.start), 3)
        // The click near the gap is 30 real minutes.
        let click = CalendarSlot.click(at: 60 + 45, day: spring, calendar: zurich)
        XCTAssertEqual(wall(click.end), "03-29 03:15")
    }

    func testDragAcrossDaysKeepsEachDaysWallTime() {
        let slot = CalendarSlot.drag(from: (day(2026, 9, 15), 60), to: (day(2026, 9, 14), 23 * 60), calendar: zurich)
        XCTAssertEqual(wall(slot.start), "09-14 23:00")
        XCTAssertEqual(wall(slot.end), "09-15 01:00")
    }

    func testAllDayDragSpansDaysExclusiveEnd() {
        let one = CalendarSlot.allDay(from: day(2026, 9, 14), to: day(2026, 9, 14), calendar: zurich)
        XCTAssertTrue(one.isAllDay)
        XCTAssertEqual(wall(one.start), "09-14 00:00")
        XCTAssertEqual(wall(one.end), "09-15 00:00")
        let backwards = CalendarSlot.allDay(from: day(2026, 9, 16), to: day(2026, 9, 14), calendar: zurich)
        XCTAssertEqual(wall(backwards.start), "09-14 00:00")
        XCTAssertEqual(wall(backwards.end), "09-17 00:00")
        let acrossDST = CalendarSlot.allDay(from: day(2026, 10, 25), to: day(2026, 10, 25), calendar: zurich)
        XCTAssertEqual(acrossDST.end.timeIntervalSince(acrossDST.start), 25 * 3600)
    }

    func testNextHalfHour() {
        func next(_ hour: Int, _ minute: Int, _ second: Int = 0) -> String {
            let now = zurich.date(from: DateComponents(year: 2026, month: 9, day: 14, hour: hour, minute: minute, second: second))!
            let slot = CalendarSlot.nextHalfHour(after: now, calendar: zurich)
            XCTAssertEqual(slot.end.timeIntervalSince(slot.start), 30 * 60)
            return wall(slot.start)
        }
        XCTAssertEqual(next(10, 5), "09-14 10:30")
        XCTAssertEqual(next(10, 29, 59), "09-14 10:30")
        XCTAssertEqual(next(10, 30), "09-14 11:00", "strictly after now")
        XCTAssertEqual(next(10, 45), "09-14 11:00")
        XCTAssertEqual(next(23, 40), "09-15 00:00")
    }

    /// 2026-03-29 in Zurich has no 02:00-03:00: a drag starting in the gap lands after it and
    /// keeps the length dragged.
    func testDragStartingInTheDSTGapKeepsItsLength() {
        var zone = Calendar(identifier: .gregorian)
        zone.timeZone = TimeZone(identifier: "Europe/Zurich")!
        let day = zone.date(from: DateComponents(year: 2026, month: 3, day: 29))!
        let slot = CalendarSlot.drag(from: (day, 135), to: (day, 210), calendar: zone) // 02:15 to 03:30
        XCTAssertEqual(slot.end.timeIntervalSince(slot.start), 75 * 60)
        XCTAssertEqual(zone.component(.hour, from: slot.start), 3)
        let short = CalendarSlot.drag(from: (day, 165), to: (day, 180), calendar: zone) // 02:45 to 03:00
        XCTAssertEqual(short.end.timeIntervalSince(short.start), 15 * 60)
    }
}
