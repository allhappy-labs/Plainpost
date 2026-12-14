#if os(macOS)
import AppKit
import PlainpostCalendarPresentation
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

@MainActor
final class CalendarWeekPanelHostedTests: XCTestCase {
    /// With Ask open over the week, the seven days divide the width beside the panel: none hides
    /// under it and no empty sliver of a column is left next to it.
    func testDaysDivideTheWidthBesideTheAskPanel() async throws {
        let width: CGFloat = 1100
        let hosted = AcceptanceHost(
            CalendarDesignPreview.view(scenario: "week").askMailSidePanel(isPresented: true) { Color.gray },
            size: NSSize(width: width, height: 700)
        )
        defer { hosted.close() }
        let ready = await hosted.waitFor { _ in (try? hosted.dayColumnWidth()) != nil }
        XCTAssertTrue(ready, hosted.axDump().joined(separator: "\n"))
        let stored = UserDefaults.standard.object(forKey: AskMailPanelLayout.widthDefaultsKey) as? Double
        let panel = AskMailPanelLayout.clamped(stored.map { CGFloat($0) } ?? AskMailPanelLayout.defaultWidth)
        // The week's hour gutter is 58 pt.
        let expected = (width - panel - 58) / 7
        XCTAssertEqual(try hosted.dayColumnWidth(), expected, accuracy: 1)
    }

    /// Without the panel the week takes the whole width.
    func testDaysDivideTheWholeWidthWithoutThePanel() async throws {
        let width: CGFloat = 1100
        let hosted = AcceptanceHost(
            CalendarDesignPreview.view(scenario: "week").askMailSidePanel(isPresented: false) { Color.gray },
            size: NSSize(width: width, height: 700)
        )
        defer { hosted.close() }
        let ready = await hosted.waitFor { _ in (try? hosted.dayColumnWidth()) != nil }
        XCTAssertTrue(ready, hosted.axDump().joined(separator: "\n"))
        XCTAssertEqual(try hosted.dayColumnWidth(), (width - 58) / 7, accuracy: 1)
    }

    /// A week with six all-day events on one day: the band shows three rows and scrolls the rest, so the hours
    /// start near the top instead of under a stack of every event.
    func testManyAllDayEventsScrollInTheWeeksBand() async throws {
        let hosted = AcceptanceHost(CalendarDesignPreview.view(scenario: "all-day-many"), size: NSSize(width: 1100, height: 700))
        defer { hosted.close() }
        let ready = await hosted.waitFor { _ in hosted.element(identifier: "calendar.week.allDay.scroll") != nil }
        XCTAssertTrue(ready, hosted.axDump().joined(separator: "\n"))
        let band = try hosted.frame(identifier: "calendar.week.allDay.scroll")
        XCTAssertEqual(band.height, 3 + 3 * 25 + 11, accuracy: 1, "three rows and half of the fourth")
    }

    /// With the band scrolled to its last rows, an all-day draft (a drag across the band, or a form opened on an
    /// all-day slot) sits on the first row: the band scrolls back to it, and the form opens beside it.
    func testAnAllDayDraftBringsTheScrolledBandBackToItsFirstRow() async throws {
        let model = CalendarDesignPreview.model(scenario: "all-day-many")
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1100, height: 700))
        defer { model.creator?.cancel(); hosted.close(); model.stop() }
        let ready = await hosted.waitFor { _ in hosted.element(identifier: "calendar.week.allDay.scroll") != nil }
        XCTAssertTrue(ready, hosted.axDump().joined(separator: "\n"))
        let band = try XCTUnwrap(hosted.views().compactMap { $0 as? NSScrollView }.first { abs($0.frame.height - (3 + 3 * 25 + 11)) < 1 },
                                 "the band's scroll view")
        let document = try XCTUnwrap(band.documentView)
        func fromTop() -> CGFloat {
            let y = band.contentView.bounds.origin.y
            return document.isFlipped ? y : document.frame.height - band.contentView.bounds.height - y
        }
        let bottom = document.frame.height - band.contentView.bounds.height
        XCTAssertGreaterThan(bottom, 50, "six rows don't fit in three and a half")
        band.contentView.scroll(to: NSPoint(x: 0, y: document.isFlipped ? bottom : 0))
        band.reflectScrolledClipView(band.contentView)
        await hosted.settle()
        XCTAssertEqual(fromTop(), bottom, accuracy: 1, "scrolled to the last rows")

        let day = try XCTUnwrap(ISO8601DateFormatter().date(from: "2026-09-17T10:00:00Z"))
        let start = model.calendar.startOfDay(for: day)
        model.beginCreate(CalendarSlot(start: start, end: try XCTUnwrap(model.calendar.date(byAdding: .day, value: 1, to: start)), isAllDay: true))
        await hosted.settle(20)
        XCTAssertEqual(model.creator?.prefill.isAllDay, true)
        XCTAssertEqual(fromTop(), 0, accuracy: 1, "the band is back on the draft's row")
        XCTAssertTrue(hosted.visibleWindows().count > 1, "the form opens: \(hosted.visibleWindows())")
    }
}
#endif
