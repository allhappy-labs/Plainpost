#if os(macOS)
import AppKit
import PlainpostCalendarPresentation
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

/// The layout rules the Mac's calendar, Ask panel, Settings sidebar and search share with the
/// mail list's grid.
@MainActor
final class MacSideScreensLayoutTests: XCTestCase {
    func testEmptyAllDayBandIsAThinLane() {
        XCTAssertEqual(CalendarAllDayBand.height(eventRows: 0, isEmpty: true), 24)
        XCTAssertEqual(CalendarAllDayBand.height(eventRows: 0, isEmpty: false), 30, "a drag or a form still gets a row")
        XCTAssertEqual(CalendarAllDayBand.height(eventRows: 3, isEmpty: false), 3 * 25 + 6)
        XCTAssertEqual(CalendarWeekGrid.Style.desktop.allDayStep, CalendarAllDayBand.rowHeight, "a pill per row")
    }

    /// The week block's second line and the now chip read the times in the user's clock, as the
    /// hour labels do (`CalendarText.time`).
    func testWeekTimesFollowTheUsersClock() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        let start = ISO8601DateFormatter().date(from: "2026-11-05T08:00:00Z")!
        let end = ISO8601DateFormatter().date(from: "2026-11-05T09:30:00Z")!
        XCTAssertEqual(CalendarText.timeRange(start: start, end: end, calendar: calendar),
                       CalendarText.time(start, calendar: calendar) + " – " + CalendarText.time(end, calendar: calendar))
        XCTAssertEqual(CalendarText.nowChipLabel(direction: .above, now: start, calendar: calendar), "↑ " + CalendarText.time(start, calendar: calendar))
        XCTAssertEqual(CalendarText.nowChipLabel(direction: .below, now: start, calendar: calendar), "↓ " + CalendarText.time(start, calendar: calendar))
    }

    /// The week's blocks: the calendar's colour at 28% under a bar in the dark, 22% on white; an
    /// unanswered invitation half of it. A dark all-day pill fills as a timed block does; on
    /// white it fills a step more strongly.
    func testBarredWeekBlocksFill() {
        XCTAssertEqual(CalendarEventLook.barFillOpacity(isUnanswered: false), 0.28)
        XCTAssertEqual(CalendarEventLook.barFillOpacity(isUnanswered: true), 0.14)
        XCTAssertEqual(CalendarEventLook.barFillOpacity(isUnanswered: false, dark: false), 0.22)
        XCTAssertEqual(CalendarEventLook.pillFillOpacity(isUnanswered: false), CalendarEventLook.barFillOpacity(isUnanswered: false))
        XCTAssertGreaterThan(CalendarEventLook.pillFillOpacity(isUnanswered: false, dark: false), CalendarEventLook.barFillOpacity(isUnanswered: false, dark: false))
    }

    func testDayHeaderAndEmptyAllDayLaneAre64pt() {
        XCTAssertEqual(CalendarDayHeader.height + CalendarAllDayBand.height(eventRows: 0, isEmpty: true), 64)
        XCTAssertLessThan(CalendarDayHeader.todayCircle, CalendarDayHeader.height)
    }

    /// Only today's column is tinted; a weekend looks like a weekday.
    func testOnlyTodaysColumnIsTinted() {
        XCTAssertEqual(PlainpostTokens.Palette.calendarColumnFill(isToday: false, isWeekend: true), .clear)
        XCTAssertEqual(PlainpostTokens.Palette.calendarColumnFill(isToday: false, isWeekend: false), .clear)
        XCTAssertEqual(PlainpostTokens.Palette.calendarColumnFill(isToday: true, isWeekend: true), PlainpostTokens.Palette.calendarToday)
        XCTAssertEqual(PlainpostTokens.Palette.calendarDayName(isToday: false, isWeekend: true), PlainpostTokens.Palette.calendarDayName(isToday: false, isWeekend: false))
    }

    func testHourLabelsCentreOnTheirLinesAndMidnightHangsBelowTheTop() {
        XCTAssertEqual(CalendarHourLabel.offset(hour: 9), -CalendarHourLabel.height / 2)
        XCTAssertEqual(CalendarHourLabel.offset(hour: 0), 0)
        XCTAssertGreaterThan(CalendarWeekView.hourScrollMargin, CalendarHourLabel.height / 2 + 16 + 4,
                             "a scrolled-to hour's label clears the now chip (4 pt in, 16 pt tall)")
    }

    func testCalendarTitleStartsWhereTheListHeadersFirstControlDraws() {
        let band = MailHeaderMetrics.titleBarHeight
        let besideRail = MailHeaderMetrics.besideRailMinX
        let tile = besideRail + CalendarWeekView.controlsLeadingPadding(titleBarInset: band, minX: besideRail)
        XCTAssertEqual(tile, MailHeaderMetrics.firstControlX, "the title's tile starts where the list header's first control does")
        XCTAssertEqual(tile + CalendarHeaderMetrics.titleHorizontalPadding, MailHeaderMetrics.firstTextX,
                       "its text where the wordmark's and a search field's do")
        let text = { (inset: CGFloat, minX: CGFloat) in
            CalendarWeekView.controlsLeadingPadding(titleBarInset: inset, minX: minX) + CalendarHeaderMetrics.titleHorizontalPadding
        }
        XCTAssertEqual(text(0, besideRail), 16, "under the band")
        XCTAssertEqual(text(band, 300), 16, "beside a pinned drawer")
        XCTAssertEqual(CalendarWeekView.controlsLeadingPadding(titleBarInset: band, minX: 0), MailHeaderMetrics.firstControlX,
                       "from the window's edge (no rail), still clear of the traffic lights")
    }

    /// Every control in the calendar's header is one height, the band's controls', so the row and the traffic
    /// lights share a centre line.
    func testCalendarHeaderControlsShareTheTrafficLightsCentreLine() {
        let band = MailHeaderMetrics.titleBarHeight
        XCTAssertEqual(CalendarHeaderMetrics.controlHeight, MailHeaderMetrics.controlSize)
        XCTAssertEqual(MailHeaderMetrics.topPadding(titleBarInset: band) + CalendarHeaderMetrics.controlHeight / 2, band / 2)
        XCTAssertEqual(MailHeaderMetrics.topPadding(titleBarInset: band) + CalendarHeaderMetrics.controlHeight + MailHeaderMetrics.bottomPadding,
                       band, "the header fills the band and no more")
    }

    func testSettingsSidebarGlyphsAreGreyUntilChosen() {
        // The sidebar's glyphs are the kit's IconTile in its glyph style, small (20 pt).
        XCTAssertEqual(IconTileLook.look(.glyph(isSelected: false), tint: .clear).glyph, PlainpostTokens.Palette.secondaryText)
        XCTAssertEqual(IconTileLook.look(.glyph(isSelected: true), tint: .clear).glyph, PlainpostTokens.Palette.accent)
        XCTAssertEqual(IconTileSize.small.side, 20)
    }

    func testSettingsSidebarAndNameFieldKeepSystemSettingsProportions() {
        XCTAssertEqual(SettingsWorkspace.sidebarWidth, 220)
        // Every settings text field is the kit's box: 260 pt, between 220 and 320, trailing.
        XCTAssertEqual(FormMetrics.macFieldWidth, 260)
        XCTAssertEqual(FormMetrics.macFieldMinWidth, 220)
        XCTAssertEqual(FormMetrics.macFieldMaxWidth, 320)
    }

    func testSearchResultsUseTheMailListsColumns() {
        XCTAssertEqual(MailSearchResultRowPresentation.senderColumnWidth, MailboxListMetrics.wide.senderMinimumWidth)
        XCTAssertEqual(
            MailSearchResultList.headerInset,
            MacMailRowNativePainter.rowInset + MailListDateHeaderMetrics.leadingInset,
            "the count line sits where the list's date headers do"
        )
    }
}
#endif
