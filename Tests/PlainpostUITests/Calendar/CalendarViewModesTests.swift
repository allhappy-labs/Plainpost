import XCTest
@testable import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostCalendarPresentation
@testable import PlainpostUI

/// The views beyond the week (3 Days, Month), the swipe's pages and the agenda reading back, on both apps.
@MainActor
final class CalendarViewModesTests: XCTestCase {
    override func setUp() async throws { CalendarModeTestDefaults.isolate() }
    override func tearDown() async throws { CalendarModeTestDefaults.restore() }

    private let now = ISO8601DateFormatter().date(from: "2026-11-16T12:00:00Z")!
    private let formatter = ISO8601DateFormatter()

    private func model(_ service: DatedEventsService, mode: CalendarViewMode) -> CalendarWeekViewModel {
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        model.timezoneID = "Europe/Zurich"
        model.mode = mode
        return model
    }

    func testMonthReadsItsWeeksInWindowsTheCoreAcceptsAsOneWindow() async throws {
        let service = DatedEventsService()
        let model = model(service, mode: .month)
        await model.load(refresh: true)
        let interval = try XCTUnwrap(model.interval)
        XCTAssertEqual(CalendarWeekLayout.dayCount(interval, calendar: model.calendar), 42, "October 26 to December 6")
        let reads = await service.windows.prefix(2)
        XCTAssertEqual(reads.count, 2)
        for window in reads {
            let days = try XCTUnwrap(formatter.date(from: window.end)).timeIntervalSince(try XCTUnwrap(formatter.date(from: window.start))) / 86_400
            XCTAssertLessThanOrEqual(days, 31)
        }
        XCTAssertEqual(reads.first?.start, formatter.string(from: interval.start))
        XCTAssertEqual(reads.first?.end, reads.last?.start, "the second part starts where the first ends")
        XCTAssertEqual(reads.last?.end, formatter.string(from: interval.end))
        XCTAssertEqual(model.snapshot?.window.start, formatter.string(from: interval.start), "one window of the whole grid")
        XCTAssertEqual(model.snapshot?.events.count, 2, "each part's event")
        let weeks = model.monthWeeks(in: interval)
        XCTAssertEqual(weeks.count, 6)
        XCTAssertEqual(weeks.flatMap(\.items).count, 2)
        model.stop()
    }

    func testASwipeDrawsTheNextPageAtOnceFromWhatWasReadAhead() async throws {
        let service = DatedEventsService()
        let model = model(service, mode: .week)
        await model.load(refresh: true)
        await model.waitForPrefetch()
        let next = try XCTUnwrap(model.pageDate(1).flatMap { model.interval(for: .week, around: $0) })
        XCTAssertEqual(model.placements(in: next).count, 1, "the next week's page draws from its read-ahead window")
        model.swipe(.week, by: 1)
        XCTAssertEqual(model.interval, next)
        XCTAssertEqual(model.placements(in: next).count, 1, "on screen before its own read ends")
        model.selectedEventID = model.placements(in: next).first?.eventID
        XCTAssertNotNil(model.selectedEvent, "a tap on it opens it before the read ends")
        await model.load(refresh: true)
        model.selectedEventID = "event-gone"
        XCTAssertNil(model.selectedEvent, "once the page's own read lands, only it answers")
        model.stop()
    }

    func testThreeDaysStepByThreeAndADayInTheWeekReadsNothingNew() async throws {
        let service = DatedEventsService()
        let model = model(service, mode: .threeDay)
        await model.load(refresh: true)
        let interval = try XCTUnwrap(model.interval)
        XCTAssertEqual(CalendarWeekLayout.dayCount(interval, calendar: model.calendar), 3)
        XCTAssertEqual(interval.start, model.calendar.startOfDay(for: now))
        await model.move(.threeDay, by: 1)
        XCTAssertEqual(model.interval?.start, model.calendar.date(byAdding: .day, value: 3, to: interval.start))
        XCTAssertEqual(CalendarText.rangeLabel(.threeDay, selected: model.selectedDate, calendar: model.calendar).isEmpty, false)

        await model.switchMode(.day)
        await model.waitForPrefetch()
        let before = await service.windows.count
        model.swipe(.day, by: 1)
        XCTAssertEqual(model.calendar.component(.day, from: model.selectedDate), 20)
        let after = await service.windows.count
        XCTAssertEqual(after, before, "Thursday to Friday stays in the week read")
        model.stop()
    }

    func testTheAgendaReadsBackFromTodayAndKeepsToday() async throws {
        let service = DatedEventsService()
        let model = model(service, mode: .agenda)
        await model.load(refresh: true)
        await model.loadEarlierAgenda()
        await model.loadEarlierAgenda()
        let windows = await service.windows
        XCTAssertEqual(windows.count, 3)
        XCTAssertEqual(windows[1].end, windows[0].start, "each earlier page ends where the last began")
        XCTAssertEqual(windows[2].end, windows[1].start)
        XCTAssertEqual(model.agendaStart.map(formatter.string), windows[2].start)
        XCTAssertTrue(model.agendaPagesBackByItself)
        let days = model.agendaDays
        XCTAssertEqual(days.filter { !$0.timed.isEmpty }.count, 3, "an event from each page")
        XCTAssertEqual(days.map(\.day), days.map(\.day).sorted(), "earliest first")
        XCTAssertTrue(days.contains { model.calendar.isDate($0.day, inSameDayAs: now) }, "today, even with nothing on")
        model.stop()
    }

    func testMonthsStepFromTheFirstAndLandOnToday() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        let january31 = try XCTUnwrap(calendar.date(from: DateComponents(year: 2027, month: 1, day: 31, hour: 12)))
        let february = try XCTUnwrap(CalendarRangeStep.month.date(january31, by: 1, calendar: calendar, now: now))
        let march = try XCTUnwrap(CalendarRangeStep.month.date(february, by: 1, calendar: calendar, now: now))
        XCTAssertEqual(calendar.component(.day, from: march), 1, "no drift through February")
        XCTAssertEqual(calendar.component(.month, from: march), 3)
        let back = try XCTUnwrap(CalendarRangeStep.month.date(january31, by: -2, calendar: calendar, now: now))
        XCTAssertTrue(calendar.isDate(back, inSameDayAs: now), "November 2026 holds today")
    }

    func testTodayFillsOnlyWhenWhatShowsLacksTodayAndTheTitleDropsThisYear() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        calendar.firstWeekday = 2
        let tomorrow = try XCTUnwrap(calendar.date(byAdding: .day, value: 1, to: now))
        let week = CalendarWeekLayout.interval(containing: now, calendar: calendar)
        XCTAssertTrue(CalendarViewMode.showsToday(.week, selected: tomorrow, interval: week, now: now, calendar: calendar))
        XCTAssertFalse(CalendarViewMode.showsToday(.day, selected: tomorrow, interval: week, now: now, calendar: calendar), "the day view shows tomorrow")
        let nextMonth = try XCTUnwrap(calendar.date(byAdding: .month, value: 1, to: now))
        XCTAssertFalse(CalendarViewMode.showsToday(.month, selected: nextMonth, interval: CalendarMonthLayout.interval(containing: nextMonth, calendar: calendar), now: now, calendar: calendar),
                       "December's grid holds no November 16, and even its leading days don't count as today's month")
        XCTAssertFalse(CalendarText.monthTitle(now, now: now, calendar: calendar).contains("2026"))
        let nextYear = try XCTUnwrap(calendar.date(byAdding: .year, value: 1, to: now))
        XCTAssertTrue(CalendarText.monthTitle(nextYear, now: now, calendar: calendar).contains("2027"))
    }
}

/// One timed event a window, at 10:00 UTC on the window's second day.
actor DatedEventsService: CalendarServing {
    var windows: [NodeCalendarWindow] = []
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.caldav], enabled: true, google: .init(clientID: "client")) }
    func connections() async throws -> [NodeCalendarConnection] {
        [.init(id: "caldav", generation: 1, kind: .caldav, sendingMailbox: "mail", attendeeAddress: "me@example.test", delivery: .email, enabled: true, calendars: [.init(id: "work", name: "Work", color: "#4A78DF", timezone: "Europe/Zurich", writable: true, scheduling: false)])]
    }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        windows.append(request.window)
        let formatter = ISO8601DateFormatter()
        let start = formatter.date(from: request.window.start)!.addingTimeInterval(86_400 + 10 * 3_600)
        let value = formatter.string(from: start), end = formatter.string(from: start.addingTimeInterval(3_600))
        let event = NodeCalendarEvent(id: "event-" + request.window.start, connectionID: "caldav", calendarID: "work", recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: "Event", location: "", notes: "", start: .init(kind: .dateTime, value: value, timezone: "UTC"), end: .init(kind: .dateTime, value: end, timezone: "UTC"), recurring: false, cancelled: false, attendeeAddress: "", response: .accepted, canEditOccurrence: false, canEditSeries: false, canRespond: false, disabledReason: "", threadID: "", messageID: "", providerLink: "")
        return .init(events: [event], window: request.window, coverage: "complete", refreshedAt: request.window.start, failures: [:], nextCursor: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

/// A read that fails if whoever asked has been cancelled by the time it answers, as a core call does.
actor CancellationSensitiveService: CalendarServing {
    let inner = DatedEventsService()
    func capabilities() async throws -> NodeCalendarCapabilities { try await inner.capabilities() }
    func connections() async throws -> [NodeCalendarConnection] { try await inner.connections() }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        try? await Task.sleep(for: .milliseconds(150))
        try Task.checkCancellation()
        return try await inner.window(request)
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

@MainActor
final class CalendarAgendaPagingCancellationTests: XCTestCase {
    override func setUp() async throws { CalendarModeTestDefaults.isolate() }
    override func tearDown() async throws { CalendarModeTestDefaults.restore() }

    /// The list pages from a row's task, which SwiftUI cancels as the row scrolls away: the page still loads, and no
    /// "Couldn't load more" shows.
    func testAPageAskedFromACancelledTaskStillLoadsAndIsNoFailure() async throws {
        let now = ISO8601DateFormatter().date(from: "2026-11-16T12:00:00Z")!
        let model = CalendarWeekViewModel(service: CancellationSensitiveService(), clock: { now })
        model.timezoneID = "Europe/Zurich"
        model.mode = .agenda
        await model.load(refresh: true)
        let firstEnd = model.agendaEnd
        let later = Task { await model.loadMoreAgenda() }
        let earlier = Task { await model.loadEarlierAgenda() }
        try await Task.sleep(for: .milliseconds(20))
        later.cancel(); earlier.cancel()
        await later.value; await earlier.value
        XCTAssertFalse(model.agendaPageFailed)
        XCTAssertFalse(model.agendaEarlierFailed)
        XCTAssertNotEqual(model.agendaEnd, firstEnd, "the next page arrived")
        XCTAssertNotNil(model.agendaStart, "the page before arrived")
        model.stop()
    }
}
