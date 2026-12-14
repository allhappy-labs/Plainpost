import Foundation
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import XCTest
@testable import PlainpostUI
import SwiftUI

/// The calendar's Day, Week and Agenda logic both apps share: one test covers the iPhone and the Mac.
@MainActor
final class CalendarViewsSharedTests: XCTestCase {
    private let now = ISO8601DateFormatter().date(from: "2026-11-05T12:00:00Z")!
    private var utc: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        calendar.locale = Locale(identifier: "en_US")
        calendar.firstWeekday = 2
        return calendar
    }

    // MARK: Modes

    /// The day view's all-day band (both apps): a row per event up to three; more show half a row and scroll, so
    /// however many all-day events (or however large the text) the hours keep the screen.
    func testTheDaysAllDayBandShowsThreeRowsAndScrollsTheRest() {
        XCTAssertEqual(CalendarDayAllDayBand.layout(rows: 0, rowHeight: 26).height, 0)
        let one = CalendarDayAllDayBand.layout(rows: 1, rowHeight: 26)
        XCTAssertEqual(one.height, 26, "one holiday is one row, not half the screen")
        XCTAssertFalse(one.scrolls)
        let three = CalendarDayAllDayBand.layout(rows: 3, rowHeight: 26)
        XCTAssertEqual(three.height, 3 * 26 + 2 * CalendarDayAllDayBand.spacing)
        XCTAssertFalse(three.scrolls)
        let many = CalendarDayAllDayBand.layout(rows: 12, rowHeight: 26)
        XCTAssertTrue(many.scrolls)
        XCTAssertEqual(many.height, 3 * 26 + 3 * CalendarDayAllDayBand.spacing + 13, "three rows and half of the fourth")
        XCTAssertEqual(CalendarDayAllDayBand.layout(rows: 40, rowHeight: 26).height, many.height, "capped whatever the count")
        // At an accessibility text size the rows grow, but still three and a half of them.
        let large = CalendarDayAllDayBand.layout(rows: 12, rowHeight: 60)
        XCTAssertEqual(large.height, 3 * 60 + 3 * CalendarDayAllDayBand.spacing + 30)
    }

    /// The week's all-day band (both apps) caps the same way: up to three rows it takes its full height; past
    /// three it shows three rows and half the next pill and scrolls, however many all-day events the week has.
    func testTheWeeksAllDayBandShowsThreeRowsAndScrollsTheRest() {
        // A window's band: rows 25 pt apart from 3 pt down, 22 pt pills, `CalendarAllDayBand.height` in full.
        func desktop(_ rows: Int) -> (height: CGFloat, scrolls: Bool) {
            CalendarDayAllDayBand.weekLayout(rows: rows, fullHeight: CalendarAllDayBand.height(eventRows: rows, isEmpty: rows == 0),
                                             top: 3, step: 25, pillHeight: 22)
        }
        XCTAssertEqual(desktop(0).height, CalendarAllDayBand.emptyHeight)
        XCTAssertFalse(desktop(0).scrolls)
        XCTAssertEqual(desktop(3).height, CalendarAllDayBand.height(eventRows: 3, isEmpty: false))
        XCTAssertFalse(desktop(3).scrolls)
        XCTAssertTrue(desktop(4).scrolls)
        XCTAssertEqual(desktop(4).height, 3 + 3 * 25 + 11, "three rows and half of the fourth pill")
        XCTAssertEqual(desktop(40).height, desktop(4).height, "capped whatever the count")
        // Other metrics: rows 20 pt apart from the top, 18 pt pills.
        let phone = CalendarDayAllDayBand.weekLayout(rows: 9, fullHeight: 9 * 20, top: 0, step: 20, pillHeight: 18)
        XCTAssertTrue(phone.scrolls)
        XCTAssertEqual(phone.height, 3 * 20 + 9)
        XCTAssertEqual(CalendarDayAllDayBand.weekLayout(rows: 2, fullHeight: 40, top: 0, step: 20, pillHeight: 18).height, 40)
    }

    /// What the scrolled week band brings into view: a draft on the first row, else the newest pill being saved.
    func testTheWeeksAllDayBandRevealsTheDraftOrTheNewestSavingPill() {
        XCTAssertNil(CalendarDayAllDayBand.weekRevealRow(draftShows: false, eventRows: 6, pendingRows: 0))
        XCTAssertEqual(CalendarDayAllDayBand.weekRevealRow(draftShows: true, eventRows: 6, pendingRows: 0), 0)
        XCTAssertEqual(CalendarDayAllDayBand.weekRevealRow(draftShows: true, eventRows: 6, pendingRows: 2), 0, "the draft is what's being made")
        XCTAssertEqual(CalendarDayAllDayBand.weekRevealRow(draftShows: false, eventRows: 6, pendingRows: 1), 6)
        XCTAssertEqual(CalendarDayAllDayBand.weekRevealRow(draftShows: false, eventRows: 6, pendingRows: 2), 7)
    }

    func testEachAppRemembersItsOwnViewWithItsOwnDefault() throws {
        let defaults = try XCTUnwrap(UserDefaults(suiteName: "CalendarViewsSharedTests.\(UUID().uuidString)"))
        XCTAssertEqual(CalendarViewMode.iPhoneStandard, .agenda, "a phone opens on the days ahead")
        XCTAssertEqual(CalendarViewMode.macStandard, .week, "a window opens on the week")
        #if os(iOS)
        XCTAssertEqual(CalendarViewMode.stored(in: defaults), .agenda)
        #else
        XCTAssertEqual(CalendarViewMode.stored(in: defaults), .week)
        #endif
        defaults.set("day", forKey: CalendarViewMode.storageKey)
        XCTAssertEqual(CalendarViewMode.stored(in: defaults), .day)
        defaults.set("week", forKey: CalendarViewMode.storageKey)
        XCTAssertEqual(CalendarViewMode.stored(in: defaults), .week)
        defaults.set("gone", forKey: CalendarViewMode.storageKey)
        XCTAssertEqual(CalendarViewMode.stored(in: defaults), .standard)
    }

    func testModeSetsWhatIsRead() {
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { [now] in now })
        model.mode = .agenda
        XCTAssertEqual(model.range, .agenda)
        model.mode = .day
        XCTAssertEqual(model.range, .week, "the day grid is one day of the week")
        XCTAssertEqual(CalendarViewMode.day.step, .day)
        XCTAssertEqual(CalendarViewMode.week.step, .week)
        XCTAssertNil(CalendarViewMode.agenda.step, "the agenda has no ‹ ›")
    }

    func testOpeningADayFromTheAgendaShowsThatDay() async throws {
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { [now] in now })
        model.mode = .agenda
        await model.start()
        let day = now.addingTimeInterval(3 * 86_400)
        await model.openDay(day)
        XCTAssertEqual(model.mode, .day)
        XCTAssertEqual(model.selectedDate, day)
        XCTAssertEqual(model.range, .week)
        model.stop()
    }

    func testStepsByADayOrAWeek() async {
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { [now] in now })
        await model.move(.day, by: 1)
        XCTAssertEqual(model.selectedDate, now.addingTimeInterval(86_400))
        await model.move(.week, by: -1)
        XCTAssertEqual(model.selectedDate, now.addingTimeInterval(-6 * 86_400))
    }

    // MARK: The day after

    func testLeftOpenOvernightTheCalendarMovesToToday() async {
        var today = now
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { today })
        await model.start()
        XCTAssertFalse(model.rollOverIfTheDayEnded(), "the same day stays")
        today = now.addingTimeInterval(86_400)
        await model.resume()
        XCTAssertTrue(model.calendar.isDate(model.selectedDate, inSameDayAs: today), "no stop and start: the new day still shows")
        model.stop()
    }

    func testOvernightLeavesAChosenDayAlone() async {
        var today = now
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { today })
        let chosen = now.addingTimeInterval(9 * 86_400)
        model.selectedDate = chosen
        await model.start()
        today = now.addingTimeInterval(86_400)
        XCTAssertFalse(model.rollOverIfTheDayEnded())
        XCTAssertEqual(model.selectedDate, chosen)
        model.stop()
    }

    func testTheSystemsDayChangeMovesAShownCalendar() async {
        var today = now
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { today })
        await model.start()
        today = now.addingTimeInterval(86_400)
        NotificationCenter.default.post(name: .NSCalendarDayChanged, object: nil)
        let deadline = Date().addingTimeInterval(5)
        while !model.calendar.isDate(model.selectedDate, inSameDayAs: today), Date() < deadline { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertTrue(model.calendar.isDate(model.selectedDate, inSameDayAs: today))
        model.stop()
    }

    // MARK: Words

    /// In the reader's own words (their locale and 24-hour choice), so only what they say is checked.
    func testHeaderAndRangeWords() throws {
        let calendar = utc
        let day = CalendarText.day(now, calendar: calendar)
        XCTAssertTrue(CalendarText.month(now, calendar: calendar).contains("2026"))
        XCTAssertTrue(day.contains("5"), day)
        let week = CalendarText.rangeLabel(.week, selected: now, calendar: calendar)
        XCTAssertEqual(week.components(separatedBy: " – ").count, 2, week)
        XCTAssertTrue(week.contains("2") && week.contains("8"), "Monday to Sunday: \(week)")
        XCTAssertEqual(CalendarText.rangeLabel(.day, selected: now, calendar: calendar), day)
        XCTAssertEqual(CalendarText.agendaHeader(now, now: now, calendar: calendar), "Today · " + day)
        XCTAssertEqual(CalendarText.agendaHeader(now.addingTimeInterval(86_400), now: now, calendar: calendar), "Tomorrow · " + CalendarText.day(now.addingTimeInterval(86_400), calendar: calendar))
        XCTAssertEqual(CalendarText.agendaHeader(now.addingTimeInterval(2 * 86_400), now: now, calendar: calendar), CalendarText.day(now.addingTimeInterval(2 * 86_400), calendar: calendar))
    }

    /// Every grid's hour labels come from one helper, in the clock the locale (and the user's
    /// 12/24-hour setting, which the current locale carries) asks for.
    func testHourLabelsFollowTheClockSetting() {
        let twelve = Locale(identifier: "en_US"), twentyFour = Locale(identifier: "en_GB")
        let normalized: (String) -> String = { $0.replacingOccurrences(of: "\u{202F}", with: " ") }
        XCTAssertEqual(normalized(CalendarText.hour(9, calendar: utc, locale: twelve)), "9:00 AM")
        XCTAssertEqual(normalized(CalendarText.hour(15, calendar: utc, locale: twelve)), "3:00 PM")
        let nine = CalendarText.hour(9, calendar: utc, locale: twentyFour)
        XCTAssertTrue(["09:00", "9:00"].contains(nine), nine)
        XCTAssertEqual(CalendarText.hour(15, calendar: utc, locale: twentyFour), "15:00")
        XCTAssertEqual(normalized(CalendarText.hour(9, calendar: utc, compact: true, locale: twelve)), "9 AM")
        XCTAssertEqual(CalendarText.hour(15, calendar: utc, compact: true, locale: twentyFour), "15")
        var tokyo = utc
        tokyo.timeZone = TimeZone(identifier: "Asia/Tokyo")!
        XCTAssertEqual(CalendarText.hour(15, calendar: tokyo, locale: twentyFour), "15:00", "the hour itself, in any zone")
        // The Day grid reads it as the Day view's times do.
        let nineToday = utc.date(bySettingHour: 9, minute: 0, second: 0, of: now)!
        XCTAssertEqual(CalendarText.hour(9, calendar: utc), CalendarText.time(nineToday, calendar: utc))
    }

    /// The Day grid keeps room above an hour scrolled to the top for its raised label, and an
    /// agenda row's popover opens below it, inside the window, not off its side.
    func testDayTopLabelRoomAndAgendaPopoverEdge() {
        XCTAssertGreaterThan(CalendarDayGrid.hourLabelRoom, CalendarDayGrid.hourLabelLift)
        XCTAssertEqual(CalendarDesktopChrome.popoverEdge(fillsWidth: true), .bottom)
        XCTAssertEqual(CalendarDesktopChrome.popoverEdge(fillsWidth: false), .trailing)
    }

    /// One look for event blocks in every grid: unanswered is fainter and dashed.
    func testEventBlocksLookTheSameInEveryGrid() {
        XCTAssertEqual(CalendarEventLook.fillOpacity(isUnanswered: false), 0.17)
        XCTAssertEqual(CalendarEventLook.fillOpacity(isUnanswered: true), 0.09)
        XCTAssertEqual(CalendarEventLook.strokeDash(isUnanswered: true), [3, 2])
        XCTAssertEqual(CalendarEventLook.strokeDash(isUnanswered: false), [])
        let sources = ["Sources/PlainpostUI/Calendar/CalendarWeekGrid.swift", "Sources/PlainpostUI/Calendar/CalendarDayGrid.swift"]
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        for path in sources {
            let source = (try? String(contentsOf: root.appendingPathComponent(path), encoding: .utf8)) ?? ""
            XCTAssertTrue(source.contains("calendarEventBlockStyle("), path)
            XCTAssertFalse(source.contains("String(format: \"%02d"), "hour labels go through CalendarText.hour: \(path)")
        }
        let week = (try? String(contentsOf: root.appendingPathComponent(sources[0]), encoding: .utf8)) ?? ""
        XCTAssertTrue(week.contains("TimelineView(.everyMinute)"), "the week's now line moves")
        XCTAssertTrue(week.contains("TimelineView(.everyMinute) { _ in") && week.contains("model.now"),
                      "each minute it reads the model's clock (a preview's fixed one too), not the last read")
    }

    // MARK: Week

    /// A calendar's colour is lifted in the dark and deepened in the light, so a provider's muted
    /// navy reads on the dark grid and a pale colour holds on white; a grey stays a grey.
    func testEventColoursAreTunedPerAppearance() {
        let navy = CalendarEventColor.rgb("#2E3B66")!
        let dark = CalendarEventColor.display(navy, dark: true)
        XCTAssertEqual(CalendarEventColor.hsb(dark).2, CalendarEventColor.darkMinBrightness, accuracy: 0.001)
        XCTAssertEqual(CalendarEventColor.hsb(dark).0, CalendarEventColor.hsb(navy).0, accuracy: 0.001, "the same hue")
        let pale = CalendarEventColor.rgb("#F5E07A")!
        XCTAssertEqual(CalendarEventColor.hsb(CalendarEventColor.display(pale, dark: false)).2, CalendarEventColor.lightMaxBrightness, accuracy: 0.001)
        let grey = CalendarEventColor.display(CalendarEventColor.rgb("#999999")!, dark: true)
        XCTAssertEqual(grey.r, grey.g, accuracy: 0.001)
        XCTAssertEqual(grey.g, grey.b, accuracy: 0.001)
        let blue = CalendarEventColor.rgb("#557AC6")!
        let roundTrip = CalendarEventColor.hsb(blue)
        let back = CalendarEventColor.fromHSB(roundTrip.0, roundTrip.1, roundTrip.2)
        XCTAssertEqual(back.r, blue.r, accuracy: 0.001)
        XCTAssertEqual(back.g, blue.g, accuracy: 0.001)
        XCTAssertEqual(back.b, blue.b, accuracy: 0.001)
        XCTAssertNil(CalendarEventColor.rgb("blue"))
    }

    /// On white, a block's fill takes its calendar's hue saturated and bright, so muted blue and
    /// green calendars (the seeded Work and Home) wash to clearly different tints at 22%, not the
    /// same grey-lavender; a grey calendar's fill stays grey.
    func testLightEventFillsKeepCalendarsApart() {
        func tint(_ hex: String) -> CalendarEventColor.RGB {
            let c = CalendarEventColor.fillDisplay(CalendarEventColor.rgb(hex)!)
            let a = CalendarEventLook.barFillOpacity(isUnanswered: false, dark: false)
            return .init(r: 1 - a * (1 - c.r), g: 1 - a * (1 - c.g), b: 1 - a * (1 - c.b))
        }
        let blue = tint("#557AC6"), green = tint("#488A78")
        XCTAssertGreaterThan(blue.b - blue.r, 0.1, "the blue fill reads blue")
        XCTAssertGreaterThan(green.g - green.r, 0.1, "the green fill reads green")
        XCTAssertGreaterThan(abs(blue.b - green.b) + abs(blue.g - green.g) + abs(blue.r - green.r), 0.08)
        let grey = CalendarEventColor.fillDisplay(CalendarEventColor.rgb("#999999")!)
        XCTAssertEqual(grey.r, grey.b, accuracy: 0.001)
    }

    /// An hour label now's red pill would touch or crowd hides (the pill reads the time in its
    /// place); every other label stays on its line.
    func testNowPillHidesOnlyTheHourLabelItCrowds() {
        let clearance = CalendarNowTime.height / 2 + CalendarHourLabel.height / 2 + CalendarNowTime.labelGap
        // 17:49 with 18:00 eleven points below: 18:00 hides.
        XCTAssertEqual(CalendarNowTime.hourLabelOpacity(labelCenterY: 960, nowY: 949), 0)
        // 18:05 with 18:00 five points above: 18:00 hides.
        XCTAssertEqual(CalendarNowTime.hourLabelOpacity(labelCenterY: 960, nowY: 965), 0)
        XCTAssertEqual(CalendarNowTime.hourLabelOpacity(labelCenterY: 960, nowY: 960 - clearance - 0.5), 1, "clear of the pill")
        XCTAssertEqual(CalendarNowTime.hourLabelOpacity(labelCenterY: 900, nowY: 950), 1, "far from now")
        XCTAssertEqual(CalendarNowTime.hourLabelOpacity(labelCenterY: 960, nowY: nil), 1, "no now on this week")
        XCTAssertEqual(CalendarNowTime.weekLineOpacity, 0.25, accuracy: 0.01)
    }

    #if os(iOS)
    /// The phone's grids grow with the text to xxxLarge and no further: at an accessibility size seven columns keep
    /// the measures they had there (the month's lanes kept room for nothing but "N more").
    func testPhoneGridsStopGrowingAtTheirCap() {
        let base = CalendarGridTypeSize.scaled(100, relativeTo: .body, at: .large)
        let capped = CalendarGridTypeSize.scaled(100, relativeTo: .body, at: .xxxLarge)
        XCTAssertEqual(base, 100, accuracy: 0.5)
        XCTAssertGreaterThan(capped, base)
        XCTAssertEqual(CalendarGridTypeSize.scaled(100, relativeTo: .body, at: .accessibility5), capped, accuracy: 0.01)
        XCTAssertEqual(CalendarGridTypeSize.scaled(1, relativeTo: .caption1, at: .accessibility3),
                       CalendarGridTypeSize.scaled(1, relativeTo: .caption1, at: .xxxLarge), accuracy: 0.001)
    }
    #endif

    /// One title rule in every week: lines break only between words. Compact (a phone's narrow
    /// columns) puts a word to a line; full (a window's) fits as many as the block takes.
    func testWeekTitleNeverBreaksAWordInTheMiddle() {
        XCTAssertEqual(CalendarEventTitle.words("Quarterly  planning\treview"), ["Quarterly", "planning", "review"])
        XCTAssertEqual(CalendarEventTitle.compactLines("Quarterly planning"), "Quarterly\nplanning")
        XCTAssertEqual(CalendarEventTitle.lineBreaks(widths: [40, 30, 20], available: 100, spacing: 3), [[0, 1, 2]])
        XCTAssertEqual(CalendarEventTitle.lineBreaks(widths: [40, 30, 20], available: 75, spacing: 3), [[0, 1], [2]], "40+3+30 fits, +3+20 doesn't")
        XCTAssertEqual(CalendarEventTitle.lineBreaks(widths: [120, 10], available: 50, spacing: 3), [[0], [1]], "a word wider than the block keeps its own line")
        XCTAssertEqual(CalendarEventTitle.lineBreaks(widths: [], available: 50, spacing: 3), [])
    }

    /// A week's column (the iPhone) and a week's header (the Mac) open the day the same way.
    func testOpeningADayFromTheWeekShowsThatDay() async {
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { [now] in now })
        model.mode = .week
        await model.start()
        let day = now.addingTimeInterval(2 * 86_400)
        await model.openDay(day)
        XCTAssertEqual(model.mode, .day)
        XCTAssertEqual(model.selectedDate, day)
        XCTAssertEqual(model.range, .week, "the same week: nothing new to read")
        model.stop()
    }

    func testAPhoneColumnReadsItsDayAndWhatIsOnIt() {
        let calendar = utc
        let monday = ISO8601DateFormatter().date(from: "2026-11-02T00:00:00Z")!
        let trip = event(
            "trip", title: "", start: .init(kind: .date, value: "2026-11-02", timezone: "UTC"), end: .init(kind: .date, value: "2026-11-05", timezone: "UTC")
        )
        let events = [event("standup", title: "Standup"), trip]
        let interval = DateInterval(start: monday, duration: 7 * 86_400)
        let placements = CalendarWeekLayout.placements(events: CalendarTimes.timed(events, calendar: calendar), interval: interval, calendar: calendar)
        let timed = placements.filter { $0.allDaySpan == 0 }, allDay = placements.filter { $0.allDaySpan > 0 }
        XCTAssertEqual(allDay.first?.allDaySpan, 3, "Monday to Wednesday")
        let tuesday = calendar.date(byAdding: .day, value: 1, to: monday)!
        XCTAssertEqual(
            CalendarWeekGrid.columnLabel(tuesday, index: 1, events: events, timed: timed, allDay: allDay, calendar: calendar),
            CalendarText.day(tuesday, calendar: calendar) + ": Untitled event, Standup", "all-day first, then the day's own"
        )
        let friday = calendar.date(byAdding: .day, value: 4, to: monday)!
        XCTAssertEqual(
            CalendarWeekGrid.columnLabel(friday, index: 4, events: events, timed: timed, allDay: allDay, calendar: calendar),
            CalendarText.day(friday, calendar: calendar) + ", nothing on"
        )
    }

    /// A window's blocks keep their roomier gaps; a phone's stay tight, as each was before the
    /// week was one view.
    func testWeekLooksPerShell() {
        XCTAssertEqual(CalendarWeekGrid.Style.phone.allDayStep, 25)
        XCTAssertEqual(CalendarWeekGrid.Style.desktop.allDayStep, 25)
        XCTAssertLessThan(CalendarWeekGrid.Style.phone.inset, CalendarWeekGrid.Style.desktop.inset)
        XCTAssertEqual(CalendarWeekGrid.Style.desktop.headerHeight, CalendarDayHeader.height, "a window's day header is one line, \"Mon 2\"")
        XCTAssertNil(CalendarWeekGrid.Style.phone.headerHeight)
    }

    // MARK: Grid geometry

    /// Three days or seven share the width beside the gutter; a window too narrow for them scrolls sideways.
    func testColumnsDivideTheWidthForThreeOrSevenDays() {
        XCTAssertEqual(CalendarWeekGrid.columnWidth(width: 402, gutter: 46, days: 7), 356 / 7, accuracy: 0.001)
        XCTAssertEqual(CalendarWeekGrid.columnWidth(width: 402, gutter: 46, days: 3), 356 / 3, accuracy: 0.001)
        XCTAssertEqual(CalendarWeekGrid.gridWidth(available: 400, gutter: 58, minimumDayWidth: 96, days: 3), 400, "three days fit a narrow window")
        XCTAssertEqual(CalendarWeekGrid.gridWidth(available: 300, gutter: 58, minimumDayWidth: 96, days: 3), 58 + 3 * 96)
    }

    /// The busy week's bug: overlapping blocks stay inside their own day's column, side by side, however many overlap
    /// and on whichever day.
    func testOverlappingBlocksStayInTheirDaysColumn() {
        let column: CGFloat = 356 / 7, gutter: CGFloat = 46
        for day in 0..<7 {
            for count in 1...4 {
                var previousMaxX = gutter + CGFloat(day) * column
                for index in 0..<count {
                    let placement = CalendarEventPlacement.make(eventID: "e\(index)", dayIndex: day, columnIndex: index, columnCount: count, startMinute: 735, endMinute: 780, allDaySpan: 0)
                    let frame = CalendarBlockFrame.timed(placement, gutter: gutter, column: column, hourHeight: 100, inset: 1.5, gap: 1.5, heightTrim: 1, minHeight: 16)
                    XCTAssertGreaterThanOrEqual(frame.minX, gutter + CGFloat(day) * column, "day \(day), \(index) of \(count)")
                    XCTAssertLessThanOrEqual(frame.maxX, gutter + CGFloat(day + 1) * column + 0.001, "day \(day), \(index) of \(count)")
                    XCTAssertGreaterThanOrEqual(frame.minX, previousMaxX - 0.001, "side by side, not over each other")
                    XCTAssertEqual(frame.width, (column - 3 - 1.5 * CGFloat(count - 1)) / CGFloat(count), accuracy: 0.001, "equal widths")
                    previousMaxX = frame.maxX
                    XCTAssertEqual(frame.minY, 1225, accuracy: 0.001, "12:15 at 100 pt an hour")
                    XCTAssertEqual(frame.height, 74, accuracy: 0.001)
                }
            }
        }
        // A late event keeps its least height without running past midnight.
        let late = CalendarEventPlacement.make(eventID: "late", dayIndex: 0, columnIndex: 0, columnCount: 1, startMinute: 1435, endMinute: 1440, allDaySpan: 0)
        let frame = CalendarBlockFrame.timed(late, gutter: 0, column: 50, hourHeight: 100, inset: 1.5, gap: 1.5, heightTrim: 1, minHeight: 16)
        XCTAssertLessThanOrEqual(frame.maxY, 2400 + 0.001)
    }

    /// An all-day bar runs across its days on its lane.
    func testAllDayBarsSitOnTheirLanesAcrossTheirDays() {
        let placement = CalendarEventPlacement.make(eventID: "leave", dayIndex: 2, columnIndex: 3, columnCount: 4, startMinute: 0, endMinute: 1440, allDaySpan: 3)
        let frame = CalendarBlockFrame.allDay(placement, column: 50, inset: 1.5, top: 4, step: 25, height: 22)
        XCTAssertEqual(frame, CGRect(x: 101.5, y: 79, width: 147, height: 22))
    }

    /// The iPhone's open all-day row: up to the cap (and one over it, which "+1 more" would take as much room as)
    /// every lane shows; past it the cap and "+N more" for the events left, or all of them once opened.
    func testOpenAllDayRowCapsItsLanes() {
        func lanes(_ count: Int) -> [CalendarEventPlacement] {
            (0..<count).map { .make(eventID: "a\($0)", dayIndex: 0, columnIndex: $0, columnCount: count, startMinute: 0, endMinute: 1440, allDaySpan: 1) }
        }
        XCTAssertEqual(CalendarAllDayLanes.shown([], showsAll: false).lanes, 0)
        XCTAssertTrue(CalendarAllDayLanes.shown(lanes(3), showsAll: false) == (3, 0))
        XCTAssertTrue(CalendarAllDayLanes.shown(lanes(5), showsAll: false) == (5, 0))
        XCTAssertTrue(CalendarAllDayLanes.shown(lanes(7), showsAll: false) == (4, 3), "the reference: four, then +3 more")
        XCTAssertTrue(CalendarAllDayLanes.shown(lanes(7), showsAll: true) == (7, 0))
        XCTAssertTrue(CalendarAllDayLanes.shown(lanes(4), extraLanes: 2, showsAll: false) == (4, 2), "pills being saved come after the events")
        XCTAssertEqual(CalendarAllDayLanes.countLabel(1), "1 event")
        XCTAssertEqual(CalendarAllDayLanes.countLabel(3), "3 events")
        // The folded row's counts come from the lanes: a long leave counts on each of its days.
        let leave = CalendarEventPlacement.make(eventID: "leave", dayIndex: 1, columnIndex: 0, columnCount: 2, startMinute: 0, endMinute: 1440, allDaySpan: 3)
        let holiday = CalendarEventPlacement.make(eventID: "holiday", dayIndex: 2, columnIndex: 1, columnCount: 2, startMinute: 0, endMinute: 1440, allDaySpan: 1)
        XCTAssertEqual(CalendarWeekLayout.allDayCounts([leave, holiday], days: 7), [0, 1, 2, 1, 0, 0, 0])
    }

    /// What a block says beside its title, by its height; a week's narrow column says only the title.
    func testBlocksShowTimeThenPlaceAsTheyGrow() {
        XCTAssertTrue(CalendarBlockDetail.parts(height: 30, narrow: false) == (false, false))
        XCTAssertTrue(CalendarBlockDetail.parts(height: 50, narrow: false) == (true, false))
        XCTAssertTrue(CalendarBlockDetail.parts(height: 75, narrow: false) == (true, true))
        XCTAssertTrue(CalendarBlockDetail.showsTitle(width: 25), "two at once in a phone week column still read")
        XCTAssertFalse(CalendarBlockDetail.showsTitle(width: 16), "three at once show their colour alone")
        XCTAssertTrue(CalendarBlockDetail.parts(height: 200, narrow: true) == (false, false))
        XCTAssertTrue(CalendarBlockDetail.isNarrow(width: 356 / 7), "a week's column")
        XCTAssertTrue(CalendarBlockDetail.isNarrow(width: 356 / 3 / 3), "three days' column split three ways")
        XCTAssertTrue(CalendarBlockDetail.isNarrow(width: 356 / 3 / 2), "three days' column split in two: its title, whole")
        XCTAssertFalse(CalendarBlockDetail.isNarrow(width: 100), "a day's column split in three keeps its time")
        XCTAssertEqual(CalendarBlockDetail.placeIcon("Sumatrastrasse 25, Zürich"), "mappin")
        XCTAssertEqual(CalendarBlockDetail.placeIcon("https://zoom.us/j/123"), "video")
        XCTAssertEqual(CalendarBlockDetail.placeIcon("Zoom"), "video")
    }

    /// The iPhone's week header: "Mo" over the date; three days: "Mon 16".
    func testPhoneHeaderWords() {
        let monday = ISO8601DateFormatter().date(from: "2026-11-16T12:00:00Z")!
        XCTAssertEqual(CalendarText.twoLetterWeekday(monday, calendar: utc), "Mo")
        XCTAssertEqual(CalendarText.shortWeekday(monday, calendar: utc), "Mon")
        XCTAssertEqual(CalendarTimeZoneList.label(utc.timeZone, at: monday), "GMT")
    }

    // MARK: Status lines

    private func lines(
        isLoading: Bool = false, hasSnapshot: Bool = true, error: String? = nil,
        connectionErrors: [String: String] = [:], notice: String? = nil, hasConnections: Bool = true
    ) -> [CalendarStatusLine] {
        CalendarStatusLine.lines(
            isLoading: isLoading, hasSnapshot: hasSnapshot, error: error,
            connectionErrors: connectionErrors, notice: notice, hasConnections: hasConnections
        )
    }

    func testTheUsualCalendarHasNoStatusLines() {
        XCTAssertEqual(lines(), [])
        XCTAssertEqual(lines(isLoading: true), [], "a refresh over what shows says nothing")
    }

    func testStatusLinesSayWhatIsWrongButNeverThatEventsAreCached() {
        XCTAssertEqual(lines(isLoading: true, hasSnapshot: false, hasConnections: false), [.loading], "the first read, nothing to show yet")
        XCTAssertEqual(lines(error: "Calendar is unavailable."), [.error("Calendar is unavailable.")], "an error, and no age of what shows instead")
        XCTAssertEqual(
            lines(connectionErrors: ["work": "events_skipped", "home": "unavailable"]),
            [.connection("home: Refresh failed"), .connection("work: Some events couldn’t be shown")], "one line a connection, in order"
        )
        XCTAssertEqual(lines(notice: "Couldn't add Budget."), [.notice("Couldn't add Budget.")])
    }

    func testNoCalendarConnectedSaysHowToConnectOne() {
        XCTAssertEqual(lines(hasConnections: false), [.empty()])
        XCTAssertEqual(lines(hasSnapshot: false, hasConnections: false), [], "not before anything was read")
        XCTAssertEqual(lines(isLoading: true, hasConnections: false), [], "nor while reading")
        XCTAssertEqual(lines(error: "Offline", hasConnections: false), [.error("Offline")], "an error says why instead")
        XCTAssertEqual(CalendarStatusLine.emptyText, "Connect Google Calendar or CalDAV to see your week.")
    }

    private func event(
        _ id: String, title: String,
        start: NodeCalendarTime = .init(kind: .dateTime, value: "2026-11-03T09:00:00Z", timezone: "UTC"),
        end: NodeCalendarTime = .init(kind: .dateTime, value: "2026-11-03T09:30:00Z", timezone: "UTC")
    ) -> NodeCalendarEvent {
        NodeCalendarEvent(
            id: id, connectionID: "c", calendarID: "work", recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: title,
            location: "", notes: "", start: start, end: end, recurring: false, cancelled: false,
            attendeeAddress: "", response: .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false,
            disabledReason: "", threadID: "", messageID: "", providerLink: ""
        )
    }

    func testAnUntitledEventIsReadAsOne() {
        let event = NodeCalendarEvent(
            id: "e", connectionID: "c", calendarID: "work", recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: "",
            location: "", notes: "", start: .init(kind: .dateTime, value: "2026-11-05T09:00:00Z", timezone: "UTC"),
            end: .init(kind: .dateTime, value: "2026-11-05T10:00:00Z", timezone: "UTC"), recurring: false, cancelled: false,
            attendeeAddress: "", response: .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false,
            disabledReason: "", threadID: "", messageID: "", providerLink: ""
        )
        let label = CalendarEventPopover.accessibilityLabel(event: event, calendarName: "Work", calendar: utc)
        XCTAssertTrue(label.hasPrefix("Untitled event, Work, "), label)
    }

    // MARK: Access

    func testAccessButtonsDoTheSameOnBothApps() {
        var opened: [PlainpostSettingsSection] = []
        var retried = 0
        for action in [CalendarAccessCopy.Action.turnOn, .ownServer, .connect, .retry, .ok, .notNow] {
            CalendarAccessCopy.perform(action, host: PlainpostSettingsHost(), openSettings: { opened.append($0) }, retry: { retried += 1 })
        }
        XCTAssertEqual(opened, [.syncNode, .syncNode, .calendars], "without the turn-on flow, Turn on goes to the Sync Node page")
        XCTAssertEqual(retried, 1)
        XCTAssertNil(CalendarAccessCopy(route: .needsSync, host: PlainpostSettingsHost())?.actions.first { $0 == .turnOn }, "a host that can't turn it on doesn't offer it")
    }

    func testAPageWithNothingToDoStillOffersRetry() {
        XCTAssertTrue(CalendarAccessPage(copy: CalendarAccessCopy(route: .serverNeedsUpdate)!, perform: { _ in }).offersRetry)
    }

    // MARK: From a conversation

    func testANewEventFromAConversationCarriesItsNames() {
        let message = MessageSummary(
            id: MessageID("m"), threadID: ThreadID("t"), from: EmailAddress("Maria.Chen@northwind.example"), fromDisplayName: "Maria Chen",
            subject: "Budget", preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false, body: "",
            sentAt: now, rfcMessageID: "<a@x>"
        )
        let start = ConversationEventPrefill.start(messages: [message], accountID: "work", ownAddresses: [], now: now, timeZone: TimeZone(identifier: "UTC")!)
        XCTAssertEqual(start.draft.title, "Budget")
        XCTAssertEqual(start.guestNames, ["maria.chen@northwind.example": "Maria Chen"])
        let empty = ConversationEventPrefill.start(messages: [], accountID: nil, ownAddresses: [], now: now, timeZone: TimeZone(identifier: "UTC")!)
        XCTAssertEqual(empty.draft.end.timeIntervalSince(empty.draft.start), 30 * 60, "nothing to read: the next half hour")
        XCTAssertTrue(empty.guestNames.isEmpty)
    }

    // MARK: Leaving the account

    func testLeavingTheNodeAccountWipesTheCachedCalendar() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("CalendarViewsSharedTests-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: root) }
        let cache = CalendarSnapshotCache(accountID: "a", appDataRoot: root)
        try cache.saveSettings(.init(timezoneID: "UTC", visibleCalendarIDs: [], showDeclined: false))
        let account = DeviceAccountModel(isNodeAccount: true)
        account.calendarCacheRoot = root
        account.membershipChanged(to: true)
        XCTAssertNotNil(try cache.loadSettings(), "staying keeps it")
        account.membershipChanged(to: false)
        XCTAssertFalse(account.isNodeAccount)
        XCTAssertNil(try cache.loadSettings(), "leaving wipes it")
    }
}
