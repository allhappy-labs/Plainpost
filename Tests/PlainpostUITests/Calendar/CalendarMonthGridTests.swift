import PlainpostCalendarPresentation
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI
#if os(macOS)
import AppKit
import SwiftUI
#endif

/// The month grid's measures and words, on both apps.
@MainActor
final class CalendarMonthGridTests: XCTestCase {
    private var zurich: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        calendar.firstWeekday = 2
        return calendar
    }

    func testRowsShareTheHeight() {
        XCTAssertEqual(CalendarMonthMetrics.rowHeight(available: 600, weeks: 6), 100)
        XCTAssertEqual(CalendarMonthMetrics.rowHeight(available: 600, weeks: 5), 120)
        XCTAssertEqual(CalendarMonthMetrics.rowHeight(available: -10, weeks: 5), 0)
        XCTAssertEqual(CalendarMonthMetrics.rowHeight(available: 600, weeks: 0), 0)
    }

    func testLanesFitTheRowUnderItsNumber() {
        let phone = CalendarMonthMetrics.phone
        // 28 for the number, 4 under the lanes, 20 a lane (the last needs no gap under it).
        XCTAssertEqual(phone.lanes(rowHeight: 28 + 4 + 18), 1)
        XCTAssertEqual(phone.lanes(rowHeight: 28 + 4 + 18 + 20 - 1), 1)
        XCTAssertEqual(phone.lanes(rowHeight: 28 + 4 + 18 + 20), 2)
        XCTAssertEqual(phone.lanes(rowHeight: 100), 3)
        XCTAssertEqual(phone.lanes(rowHeight: 10), 1, "always room for \"N more\"")
        XCTAssertGreaterThan(CalendarMonthMetrics.desktop.lanes(rowHeight: 160), phone.lanes(rowHeight: 100), "a window's taller rows show more")
    }

    func testLargerTextTakesTallerLanes() {
        let large = CalendarMonthMetrics.phone.scaled(1.5)
        XCTAssertEqual(large.laneHeight, 27)
        XCTAssertEqual(large.numberHeight, 42)
        XCTAssertLessThan(large.lanes(rowHeight: 100), CalendarMonthMetrics.phone.lanes(rowHeight: 100))
    }

    func testAnEventSitsOverItsDaysInItsLane() {
        let phone = CalendarMonthMetrics.phone
        XCTAssertEqual(phone.frame(dayIndex: 0, span: 1, lane: 0, column: 50), CGRect(x: 2, y: 28, width: 46, height: 18))
        XCTAssertEqual(phone.frame(dayIndex: 2, span: 3, lane: 2, column: 50), CGRect(x: 102, y: 68, width: 146, height: 18))
    }

    /// The last week's first day of the next month is dimmed with the rest of them, not read as the month's own.
    func testTheNextMonthsFirstIsNotTheMonths() throws {
        let calendar = zurich
        let november = try XCTUnwrap(calendar.dateInterval(of: .month, for: XCTUnwrap(calendar.date(from: DateComponents(year: 2026, month: 11, day: 16)))))
        let day = { (month: Int, day: Int) in calendar.date(from: DateComponents(year: 2026, month: month, day: day))! }
        XCTAssertTrue(CalendarMonthDayText.isInMonth(day(11, 1), month: november))
        XCTAssertTrue(CalendarMonthDayText.isInMonth(day(11, 30), month: november))
        XCTAssertFalse(CalendarMonthDayText.isInMonth(day(12, 1), month: november), "the month's end")
        XCTAssertFalse(CalendarMonthDayText.isInMonth(day(10, 31), month: november))
        XCTAssertTrue(CalendarMonthDayText.isInMonth(day(12, 1), month: nil))
    }

    func testADayReadsItsEventsAndHasADatedIdentifier() throws {
        let calendar = zurich
        let day = try XCTUnwrap(calendar.date(from: DateComponents(year: 2026, month: 11, day: 16, hour: 12)))
        XCTAssertEqual(CalendarMonthDayText.identifier(day, calendar: calendar), "calendar.month.day.2026-11-16")
        let label = CalendarMonthDayText.label(day, titles: ["Stand-up", "Lunch"], isToday: false, calendar: calendar)
        XCTAssertTrue(label.hasSuffix(": Stand-up, Lunch"), label)
        XCTAssertTrue(label.contains("16"), label)
        XCTAssertTrue(CalendarMonthDayText.label(day, titles: [], isToday: true, calendar: calendar).hasPrefix("Today, "))
        XCTAssertTrue(CalendarMonthDayText.label(day, titles: [], isToday: false, calendar: calendar).hasSuffix(", nothing on"))
    }

    func testADayListsItsBarsFirstThenItsTimesByStart() {
        let week = CalendarMonthLayout.Week(start: .distantPast, days: [], items: [
            .init(eventID: "late", dayIndex: 1, span: 1, lane: 1, isBar: false, startMinute: 900),
            .init(eventID: "early", dayIndex: 1, span: 1, lane: 2, isBar: false, startMinute: 540),
            .init(eventID: "leave", dayIndex: 0, span: 3, lane: 0, isBar: true, startMinute: 0),
            .init(eventID: "other", dayIndex: 4, span: 1, lane: 0, isBar: false, startMinute: 0),
        ])
        XCTAssertEqual(CalendarMonthDayText.items(on: 1, in: week).map(\.eventID), ["leave", "early", "late"])
    }

    #if os(macOS)
    /// The Mac's month: whole weeks under the window's header, each day one element that reads its events, and a click
    /// on a day opens it in the Day view.
    func testTheWindowsMonthShowsTheWeeksAndADayOpensIt() async throws {
        let model = CalendarDesignPreview.model(scenario: "busy")
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1180, height: 760))
        defer { hosted.close(); model.stop() }
        let loaded = await hosted.waitFor { _ in !model.placements.isEmpty }
        XCTAssertTrue(loaded)
        await model.switchMode(.month)
        let today = "calendar.month.day.2026-09-16"
        let ready = await hosted.waitFor { _ in hosted.element(identifier: today).map { HostedAX.texts($0).joined().contains("Team stand-up") } ?? false }
        XCTAssertTrue(ready, hosted.axDump().joined(separator: "\n"))
        XCTAssertNotNil(hosted.element(identifier: "calendar.month.day.2026-09-01"))
        XCTAssertNotNil(hosted.element(identifier: "calendar.month.day.2026-09-30"))
        XCTAssertTrue(hosted.elements().contains { (HostedAX.identifier($0) ?? "").hasPrefix("calendar.event.leave-") }, "a leave bar is a button of its own")
        XCTAssertTrue(hosted.allTexts().contains { $0.hasSuffix(" more") || $0.contains(" more on ") }, "a busy day says how many more")

        if let directory = ProcessInfo.processInfo.environment["PLAINPOST_MONTH_SCREENSHOTS"], !directory.isEmpty {
            for (name, appearance) in [("mac-month-light", NSAppearance.Name.aqua), ("mac-month-dark", .darkAqua)] {
                hosted.window.appearance = NSAppearance(named: appearance)
                await hosted.settle(20)
                try capture(hosted.window, to: URL(fileURLWithPath: directory).appendingPathComponent(name + ".png"))
            }
        }

        try await hosted.press(identifier: today)
        let opened = await hosted.waitFor { _ in model.mode == .day }
        XCTAssertTrue(opened)
        XCTAssertEqual(CalendarMonthDayText.identifier(model.selectedDate, calendar: model.calendar), today)
    }

    private func capture(_ window: NSWindow, to url: URL) throws {
        let view = try XCTUnwrap(window.contentView?.superview ?? window.contentView)
        view.layoutSubtreeIfNeeded()
        let rep = try XCTUnwrap(view.bitmapImageRepForCachingDisplay(in: view.bounds))
        view.cacheDisplay(in: view.bounds, to: rep)
        try FileManager.default.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
        try XCTUnwrap(rep.representation(using: .png, properties: [:])).write(to: url)
    }
    #endif
}
