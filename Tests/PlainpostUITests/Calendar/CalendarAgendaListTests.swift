#if os(macOS)
import AppKit
import SwiftUI
#endif
import XCTest
import PlainpostNodeTransport
@testable import PlainpostAccountRuntime
import PlainpostCalendarPresentation
@_spi(DesignPreview) @testable import PlainpostUI

/// The agenda's decisions, on both apps: where it opens, what its headers say, which days read quieter.
final class CalendarAgendaListTests: XCTestCase {
    private var calendar: Calendar {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "Europe/Zurich")!
        return calendar
    }
    private let now = ISO8601DateFormatter().date(from: "2026-09-16T10:00:00Z")!

    private func day(_ offset: Int) -> Date {
        calendar.date(byAdding: .day, value: offset, to: calendar.startOfDay(for: now))!
    }

    func testItOpensOnTodayWhenTodayWasRead() {
        let days = [day(-3), day(-1), day(0), day(2)]
        XCTAssertEqual(CalendarAgendaPresentation.openingDay(days, now: now, start: day(0), calendar: calendar), day(0))
    }

    func testAFirstPageElsewhereOpensWhereItStarts() {
        // The page starts on the 20th, with days read back before it.
        let days = [day(-2), day(3), day(5), day(9)]
        XCTAssertEqual(CalendarAgendaPresentation.openingDay(days, now: now, start: day(4), calendar: calendar), day(5), "the first day on or after its start")
        XCTAssertEqual(CalendarAgendaPresentation.openingDay([day(-2), day(1)], now: now, start: day(4), calendar: calendar), day(1), "else the last before it")
        XCTAssertNil(CalendarAgendaPresentation.openingDay([], now: now, start: day(4), calendar: calendar))
    }

    func testHeadersNameYesterdayTodayAndTomorrow() {
        let name = { CalendarText.day(self.day($0), calendar: self.calendar) }
        XCTAssertEqual(CalendarAgendaPresentation.header(day(-1), now: now, calendar: calendar), "Yesterday · " + name(-1))
        XCTAssertEqual(CalendarAgendaPresentation.header(day(0), now: now, calendar: calendar), "Today · " + name(0))
        XCTAssertEqual(CalendarAgendaPresentation.header(day(1), now: now, calendar: calendar), "Tomorrow · " + name(1))
        XCTAssertEqual(CalendarAgendaPresentation.header(day(-2), now: now, calendar: calendar), name(-2))
    }

    func testDaysGoneByReadQuieter() {
        XCTAssertEqual(CalendarAgendaPresentation.tone(day(-1), now: now, calendar: calendar), .past)
        XCTAssertEqual(CalendarAgendaPresentation.tone(day(0), now: now, calendar: calendar), .today)
        XCTAssertEqual(CalendarAgendaPresentation.tone(day(1), now: now, calendar: calendar), .upcoming)
    }

    func testAnEmptyStretchNamesItsDays() {
        let text = CalendarAgendaPresentation.empty(from: day(4), to: day(34), calendar: calendar)
        XCTAssertEqual(text, "Nothing planned " + CalendarText.range(day(4), day(33), calendar: calendar), "the end is exclusive")
    }

    /// The end of the list, measured on the scroll view: near once the last row is within a screen or so of its
    /// bottom edge, the floating nav's inset counted.
    func testTheEndIsNearWithinAboutAScreen() {
        // 10 000 pt of days in a 700 pt list, 90 pt of nav under its end: the furthest offset is 9 390.
        XCTAssertTrue(CalendarAgendaPresentation.isNearBottom(offset: 9_390, visible: 700, content: 10_000, bottomInset: 90), "at the end")
        XCTAssertTrue(CalendarAgendaPresentation.isNearBottom(offset: 8_700, visible: 700, content: 10_000, bottomInset: 90), "a screen before it")
        XCTAssertFalse(CalendarAgendaPresentation.isNearBottom(offset: 7_000, visible: 700, content: 10_000, bottomInset: 90))
        XCTAssertTrue(CalendarAgendaPresentation.isNearBottom(offset: 0, visible: 700, content: 0, bottomInset: 0), "nothing laid out yet")
    }

    /// The next days read by themselves whenever the end is near and nothing stands in the way, each time again:
    /// a read ending (whatever it brought) leaves the decision to be made once more, not to "Show more".
    func testTheNextDaysReadWheneverTheEndIsNear() {
        func reads(near: Bool = true, visible: Bool = true, byItself: Bool = true, failed: Bool = false, loading: Bool = false, first: Bool = true) -> Bool {
            CalendarAgendaPresentation.readsLater(nearBottom: near, isVisible: visible, pagesByItself: byItself, failed: failed, isLoading: loading, hasFirstPage: first)
        }
        XCTAssertTrue(reads())
        XCTAssertFalse(reads(near: false), "the end out of view")
        XCTAssertFalse(reads(loading: true), "one read at a time; its end asks again")
        XCTAssertFalse(reads(failed: true), "a failure waits for Try again")
        XCTAssertFalse(reads(byItself: false), "past a year it waits to be asked")
        XCTAssertFalse(reads(visible: false))
        XCTAssertFalse(reads(first: false))
    }

    /// Between local and UTC midnight (00:30 in Zürich is 23:30 UTC the day before) the agenda's first page and its
    /// today are the local day, on both apps (#16 suspected a UTC day there; it was not).
    @MainActor
    func testJustAfterLocalMidnightTodayIsTheLocalDay() throws {
        let now = ISO8601DateFormatter().date(from: "2026-11-18T23:30:00Z")!
        let model = CalendarWeekViewModel(service: DatedEventsService(), clock: { now })
        model.timezoneID = "Europe/Zurich"
        model.range = .agenda
        let calendar = model.calendar
        let today = calendar.startOfDay(for: now)
        XCTAssertEqual(CalendarAgendaPresentation.headerID(today, calendar: calendar), "calendar.agenda.day.2026-11-19")
        let interval = try XCTUnwrap(model.interval)
        XCTAssertEqual(interval.start, today, "the first page starts on the local day")
        XCTAssertEqual(model.agendaDays.map(\.day), [today], "today, with nothing read yet")
        XCTAssertEqual(CalendarAgendaPresentation.header(today, now: now, calendar: calendar), "Today · " + CalendarText.day(today, calendar: calendar))
        XCTAssertEqual(CalendarAgendaPresentation.openingDay([today], now: now, start: interval.start, calendar: calendar), today)
    }

    func testHeaderIdentifiersAreTheDaysDate() {
        XCTAssertEqual(CalendarAgendaPresentation.headerID(day(0), calendar: calendar), "calendar.agenda.day.2026-09-16")
        XCTAssertEqual(CalendarAgendaPresentation.headerID(day(-16), calendar: calendar), "calendar.agenda.day.2026-08-31")
    }
}

#if os(macOS)
/// The Mac's agenda in a window: it opens on today with the month before read above it, reads further back as the
/// top comes into view, and what is on screen stays where it is as those days arrive.
@MainActor
final class CalendarAgendaHostedTests: XCTestCase {
    func testItOpensOnTodayAndEarlierDaysDontMoveWhatIsInView() async throws {
        let model = CalendarDesignPreview.model(scenario: "busy")
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1100, height: 700))
        defer { hosted.close(); model.stop() }
        let started = await hosted.waitFor(seconds: 15) { _ in model.isVisible && model.snapshot != nil }
        XCTAssertTrue(started)
        await model.switchMode(.agenda)
        let opened = await hosted.waitFor(seconds: 15) { _ in model.agendaStart != nil && !model.isLoadingEarlierAgenda }
        XCTAssertTrue(opened, "the month before reads at once")
        await hosted.settle(20)
        let scroll = try XCTUnwrap(hosted.views().compactMap { $0 as? NSScrollView }.max { $0.frame.height < $1.frame.height })
        let list = try XCTUnwrap(scroll.window).convertToScreen(scroll.convert(scroll.bounds, to: nil))
        XCTAssertEqual(try hosted.frame(identifier: "calendar.agenda.day.2026-09-16").maxY, list.maxY, accuracy: 2, "today on top, the month before above it")
        try snapshot(hosted, "mac-agenda-opens-on-today")

        // Up to the top, as a person scrolls (SwiftUI keeps its place over a clip view moved underneath it).
        let start = model.agendaStart
        let first = try XCTUnwrap(model.agendaDays.first?.day)
        let id = CalendarAgendaPresentation.headerID(first, calendar: model.calendar)
        func atTop() -> Bool { (try? hosted.frame(identifier: id)).map { $0.maxY < list.maxY - 40 } ?? false }
        for _ in 0..<200 where !atTop() { try await hosted.wheel(scroll, by: 600) }
        let before = try hosted.frame(identifier: id)
        let read = await hosted.waitFor(seconds: 15) { _ in model.agendaStart != start && !model.isLoadingEarlierAgenda }
        XCTAssertTrue(read, "the top in view reads the month before")
        await hosted.settle(20)
        XCTAssertLessThan(try XCTUnwrap(model.agendaDays.first?.day), first, "above the day that was first")
        XCTAssertEqual(try hosted.frame(identifier: id).maxY, before.maxY, accuracy: 2, "which stays where it was")
        try snapshot(hosted, "mac-agenda-read-back")
    }

    /// Scrolling down reads the next days by itself, page after page, without "Show more" being pressed.
    func testScrollingDownReadsTheNextDaysByItself() async throws {
        let model = CalendarDesignPreview.model(scenario: "busy")
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1100, height: 700))
        defer { hosted.close(); model.stop() }
        let started = await hosted.waitFor(seconds: 15) { _ in model.isVisible && model.snapshot != nil }
        XCTAssertTrue(started)
        await model.switchMode(.agenda)
        let opened = await hosted.waitFor(seconds: 15) { _ in model.agendaStart != nil && !model.isLoadingEarlierAgenda }
        XCTAssertTrue(opened)
        await hosted.settle(20)
        let scroll = try XCTUnwrap(hosted.views().compactMap { $0 as? NSScrollView }.max { $0.frame.height < $1.frame.height })
        let first = try XCTUnwrap(model.interval)
        func pages() -> Int { Int(((model.agendaEnd ?? first.end).timeIntervalSince(first.start) / 86_400 / Double(CalendarWeekViewModel.agendaPageDays)).rounded()) }
        for _ in 0..<600 where pages() < 4 { try await hosted.wheel(scroll, by: -900) }
        XCTAssertGreaterThanOrEqual(pages(), 4, "three pages read by scrolling alone: \(model.agendaEnd.map(String.init(describing:)) ?? "none")")
        XCTAssertFalse(model.agendaPageFailed)
    }

    /// A read of the next days that ends without bringing them (dropped as the first page was read again in another
    /// zone, while the end was in view) still leaves the list reading ahead by itself: the list asked again only when
    /// the days read changed, so it waited on "Show more".
    func testAReadDroppedWithTheEndInViewReadsAgainByItself() async throws {
        let now = ISO8601DateFormatter().date(from: "2026-11-16T12:00:00Z")!
        let service = HeldLaterPageService(heldAfter: now.addingTimeInterval(20 * 86_400), zone: "Europe/Zurich")
        let model = CalendarWeekViewModel(service: service, clock: { now })
        model.timezoneID = "Europe/Zurich"
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1100, height: 700))
        defer { hosted.close(); model.stop() }
        let started = await hosted.waitFor(seconds: 15) { _ in model.isVisible && model.snapshot != nil }
        XCTAssertTrue(started)
        await model.switchMode(.agenda)
        // One event a page: the end stays in view, and the next days are asked for at once. That read is held.
        let held = await hosted.waitFor(seconds: 15) { _ in model.isLoadingMoreAgenda }
        XCTAssertTrue(held, "the end in view reads the next days")
        model.timezoneID = "Asia/Tokyo"
        let reread = await hosted.waitFor(seconds: 15) { _ in model.snapshot?.window.timezone == "Asia/Tokyo" && !model.isLoading }
        XCTAssertTrue(reread, "the first page again, in the new zone")
        await hosted.settle(20)
        await service.release()
        let read = await hosted.waitFor(seconds: 15) { _ in model.agendaEnd != nil && !model.isLoadingMoreAgenda }
        XCTAssertTrue(read, "the next days read again by themselves, nothing pressed")
        XCTAssertFalse(model.agendaPageFailed)
    }

    /// With `PLAINPOST_DESIGN_SNAPSHOT_DIR` set, the window as a PNG there.
    private func snapshot(_ hosted: AcceptanceHost, _ name: String) throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_DESIGN_SNAPSHOT_DIR"], !path.isEmpty else { return }
        let view = hosted.hostingView
        let bitmap = try XCTUnwrap(view.bitmapImageRepForCachingDisplay(in: view.bounds))
        view.cacheDisplay(in: view.bounds, to: bitmap)
        try XCTUnwrap(bitmap.representation(using: .png, properties: [:])).write(to: URL(fileURLWithPath: path).appendingPathComponent(name + ".png"))
    }
}

/// One event a page (`DatedEventsService`); the first read of a page after `heldAfter` in `zone` waits for `release()`.
actor HeldLaterPageService: CalendarServing {
    let inner = DatedEventsService()
    let heldAfter: Date
    let zone: String
    private var holding = true
    private var waiting: CheckedContinuation<Void, Never>?
    init(heldAfter: Date, zone: String) { self.heldAfter = heldAfter; self.zone = zone }
    func release() { holding = false; waiting?.resume(); waiting = nil }
    func capabilities() async throws -> NodeCalendarCapabilities { try await inner.capabilities() }
    func connections() async throws -> [NodeCalendarConnection] { try await inner.connections() }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        if holding, request.window.timezone == zone, let start = ISO8601DateFormatter().date(from: request.window.start), start > heldAfter {
            await withCheckedContinuation { waiting = $0 }
        }
        return try await inner.window(request)
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}
#endif
