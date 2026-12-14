import Foundation
import XCTest
@testable import PlainpostUI

/// The window header's title: in the reader's own words, so only its parts and spans are checked.
final class CalendarHeaderTitleTests: XCTestCase {
    private var utc: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        calendar.firstWeekday = 2
        return calendar
    }

    private func date(_ iso: String) -> Date { ISO8601DateFormatter().date(from: iso + "T12:00:00Z")! }

    func testAWeekInOneMonthNamesItWithItsYearApart() {
        let title = CalendarHeaderTitle.make(mode: .week, selected: date("2026-11-18"), calendar: utc)
        XCTAssertEqual(title, CalendarHeaderTitle.make(mode: .month, selected: date("2026-11-18"), calendar: utc))
        XCTAssertEqual(title.year, "2026")
        XCTAssertFalse(title.title.contains("2026"), title.title)
        XCTAssertFalse(title.title.contains("–"), title.title)
        XCTAssertEqual(title.spoken, title.title + " 2026")
    }

    func testAWeekIntoTheNextMonthNamesBoth() {
        // Monday 30 November to Sunday 6 December.
        let title = CalendarHeaderTitle.make(mode: .week, selected: date("2026-12-02"), calendar: utc)
        XCTAssertEqual(title.title.components(separatedBy: " – ").count, 2, title.title)
        XCTAssertEqual(title.year, "2026")
        // Three days from 31 October run into November too.
        let three = CalendarHeaderTitle.make(mode: .threeDay, selected: date("2026-10-31"), calendar: utc)
        XCTAssertEqual(three.title.components(separatedBy: " – ").count, 2, three.title)
        // And from the 1st they don't.
        XCTAssertFalse(CalendarHeaderTitle.make(mode: .threeDay, selected: date("2026-11-01"), calendar: utc).title.contains("–"))
    }

    func testAWeekIntoTheNextYearKeepsTheFirstYearWithItsMonth() {
        // Monday 28 December 2026 to Sunday 3 January 2027.
        let title = CalendarHeaderTitle.make(mode: .week, selected: date("2026-12-30"), calendar: utc)
        XCTAssertEqual(title.year, "2027")
        XCTAssertTrue(title.title.contains("2026"), title.title)
        XCTAssertFalse(title.title.contains("2027"), title.title)
    }

    func testTheDayNamesItself() {
        let day = date("2026-11-18")
        let title = CalendarHeaderTitle.make(mode: .day, selected: day, calendar: utc)
        XCTAssertEqual(title.title, CalendarText.day(day, calendar: utc))
        XCTAssertEqual(title.year, "2026")
        let compact = CalendarHeaderTitle.make(mode: .day, selected: day, calendar: utc, compact: true)
        XCTAssertLessThan(compact.title.count, title.title.count, compact.title)
        XCTAssertTrue(compact.title.contains("18"), compact.title)
    }

    func testCompactShortensTheMonth() {
        let full = CalendarHeaderTitle.make(mode: .agenda, selected: date("2026-11-18"), calendar: utc)
        let compact = CalendarHeaderTitle.make(mode: .agenda, selected: date("2026-11-18"), calendar: utc, compact: true)
        XCTAssertLessThan(compact.title.count, full.title.count)
        XCTAssertEqual(compact.year, full.year)
    }
}
