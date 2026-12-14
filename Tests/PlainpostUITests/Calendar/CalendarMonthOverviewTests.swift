import XCTest
@testable import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostCalendarPresentation
@testable import PlainpostUI

/// The title's month card, on both apps: what it reads for any month paged to, and what each week and day shows.
@MainActor
final class CalendarMonthOverviewTests: XCTestCase {
    override func setUp() async throws { CalendarModeTestDefaults.isolate() }
    override func tearDown() async throws { CalendarModeTestDefaults.restore() }

    private let now = ISO8601DateFormatter().date(from: "2026-11-16T12:00:00Z")!

    private func model(_ service: OverviewEventsService, mode: CalendarViewMode) -> CalendarWeekViewModel {
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        model.timezoneID = "Europe/Zurich"
        model.mode = mode
        return model
    }

    private func date(_ year: Int, _ month: Int, _ day: Int, in calendar: Calendar) throws -> Date {
        try XCTUnwrap(calendar.date(from: DateComponents(year: year, month: month, day: day)))
    }

    // MARK: Reading

    func testAnyMonthPagedToIsReadFromTheDeviceCopyWithTheMonthsBesideIt() async throws {
        let service = OverviewEventsService()
        let model = model(service, mode: .week)
        await model.load(refresh: true)
        await model.waitForPrefetch()
        let march = try date(2027, 3, 1, in: model.calendar)
        XCTAssertNil(model.overview(march), "not read yet")
        let before = await service.requests.count
        await model.readOverview(around: march)
        let reads = await service.requests.dropFirst(before)
        XCTAssertFalse(reads.isEmpty)
        XCTAssertTrue(reads.allSatisfy { !$0.refresh }, "the device's copy, no provider traffic")
        let grid = try XCTUnwrap(model.overview(march))
        XCTAssertEqual(grid.weeks.count, 5, "March 2027 starts on a Monday")
        XCTAssertNotNil(model.overview(try date(2027, 2, 1, in: model.calendar)), "the month before, read ahead")
        XCTAssertNotNil(model.overview(try date(2027, 4, 1, in: model.calendar)), "and the month after")
        let tenth = try date(2027, 3, 10, in: model.calendar)
        let week = try XCTUnwrap(grid.weeks.first { $0.days.contains { model.calendar.isDate($0, inSameDayAs: tenth) } })
        let day = try XCTUnwrap(week.days.firstIndex { model.calendar.isDate($0, inSameDayAs: tenth) })
        XCTAssertEqual(CalendarMonthOverview.dots(on: day, in: week), ["m1", "m2", "m3"], "by start, three at most")
        XCTAssertEqual(CalendarMonthOverview.eventCount(on: day, in: week), 5, "four meetings and the trip")
        XCTAssertEqual(CalendarMonthOverview.bars(in: week).map(\.eventID), ["trip"])
        model.stop()
    }

    func testTheMonthOnScreenAndThoseReadAheadAreNotReadAgain() async throws {
        let service = OverviewEventsService()
        let model = model(service, mode: .month)
        await model.load(refresh: true)
        await model.waitForPrefetch()
        let before = await service.requests.count
        await model.readOverview(around: now)
        let after = await service.requests.count
        XCTAssertEqual(after, before, "November on screen, October and December read ahead")
        XCTAssertNotNil(model.overview(now))
        model.stop()
    }

    func testAMonthShownAgainIsReadAgainButItsNeighboursOnce() async throws {
        let service = OverviewEventsService()
        let model = model(service, mode: .week)
        await model.load(refresh: true)
        await model.waitForPrefetch()
        let calendar = model.calendar
        await model.readOverview(around: try date(2027, 3, 1, in: calendar))
        let before = await service.requests.count
        await model.readOverview(around: try date(2027, 4, 1, in: calendar))
        let starts = await service.requests.dropFirst(before).map(\.window.start)
        let formatter = ISO8601DateFormatter()
        let april = try XCTUnwrap(CalendarMonthLayout.interval(containing: try date(2027, 4, 1, in: calendar), calendar: calendar))
        let march = try XCTUnwrap(CalendarMonthLayout.interval(containing: try date(2027, 3, 1, in: calendar), calendar: calendar))
        let may = try XCTUnwrap(CalendarMonthLayout.interval(containing: try date(2027, 5, 1, in: calendar), calendar: calendar))
        XCTAssertTrue(starts.contains(formatter.string(from: april.start)), "the month shown, fresh")
        XCTAssertTrue(starts.contains(formatter.string(from: may.start)), "the month after, new")
        XCTAssertFalse(starts.contains(formatter.string(from: march.start)), "the month before, read already")
        model.stop()
    }

    func testHiddenCalendarsAndDeclinedEventsStayOutWithoutAnotherRead() async throws {
        let service = OverviewEventsService()
        let model = model(service, mode: .week)
        await model.load(refresh: true)
        let march = try date(2027, 3, 1, in: model.calendar)
        await model.readOverview(around: march)
        XCTAssertNotNil(model.overview(march)?.events["personal-1"])
        XCTAssertNil(model.overview(march)?.events["declined"], "declined stays out")
        let before = await service.requests.count
        model.setCalendar(false, connectionID: "caldav", calendarID: "personal")
        XCTAssertNil(model.overview(march)?.events["personal-1"])
        XCTAssertNotNil(model.overview(march)?.events["m1"])
        model.showDeclined = true
        XCTAssertNotNil(model.overview(march)?.events["declined"])
        let after = await service.requests.count
        XCTAssertEqual(after, before)
        model.stop()
    }

    func testAFewMonthsAreKeptAndAnotherZoneDropsThem() async throws {
        let service = OverviewEventsService()
        let model = model(service, mode: .week)
        await model.load(refresh: true)
        let calendar = model.calendar
        let january = try date(2027, 1, 1, in: calendar)
        for month in [1, 4, 7, 10] { await model.readOverview(around: try date(2027, month, 1, in: calendar)) }
        XCTAssertNil(model.overview(january), "the earliest read gave way")
        let october = try date(2027, 10, 1, in: calendar)
        XCTAssertNotNil(model.overview(october))
        model.timezoneID = "America/New_York"
        XCTAssertNil(model.overview(october), "read in another zone")
        model.stop()
    }

    // MARK: What a week and a day show

    private func week(_ items: [CalendarMonthLayout.Item]) -> CalendarMonthLayout.Week {
        CalendarMonthLayout.Week(start: now, days: (0..<7).map { now.addingTimeInterval(Double($0) * 86_400) }, items: items)
    }

    func testADayShowsAtMostThreeDotsForItsTimedEventsByStart() {
        let week = week([
            .init(eventID: "late", dayIndex: 1, span: 1, lane: 1, isBar: false, startMinute: 900),
            .init(eventID: "early", dayIndex: 1, span: 1, lane: 2, isBar: false, startMinute: 480),
            .init(eventID: "noon", dayIndex: 1, span: 1, lane: 3, isBar: false, startMinute: 720),
            .init(eventID: "evening", dayIndex: 1, span: 1, lane: 4, isBar: false, startMinute: 1_140),
            .init(eventID: "leave", dayIndex: 0, span: 4, lane: 0, isBar: true, startMinute: 0),
            .init(eventID: "other-day", dayIndex: 2, span: 1, lane: 1, isBar: false, startMinute: 600),
        ])
        XCTAssertEqual(CalendarMonthOverview.dots(on: 1, in: week), ["early", "noon", "late"])
        XCTAssertEqual(CalendarMonthOverview.dots(on: 0, in: week), [], "a bar is no dot")
        XCTAssertEqual(CalendarMonthOverview.eventCount(on: 1, in: week), 5)
    }

    func testAWeekShowsOneLaneOfBars() {
        let week = week([
            .init(eventID: "second", dayIndex: 3, span: 4, lane: 0, isBar: true, startMinute: 0),
            .init(eventID: "first", dayIndex: 0, span: 2, lane: 0, isBar: true, startMinute: 0),
            .init(eventID: "under", dayIndex: 0, span: 7, lane: 1, isBar: true, startMinute: 0),
            .init(eventID: "timed", dayIndex: 2, span: 1, lane: 0, isBar: false, startMinute: 600),
        ])
        XCTAssertEqual(CalendarMonthOverview.bars(in: week).map(\.eventID), ["first", "second"])
    }

    /// The bars' lane over the numbers: in every week once any week has a bar (one rhythm), in none without.
    func testTheBarLaneShowsOnlyInAMonthWithBars() {
        let plain = week([.init(eventID: "timed", dayIndex: 2, span: 1, lane: 0, isBar: false, startMinute: 600)])
        let leave = week([.init(eventID: "leave", dayIndex: 0, span: 3, lane: 0, isBar: true, startMinute: 0)])
        XCTAssertFalse(CalendarMonthOverview.showsBarLane([plain, plain]))
        XCTAssertTrue(CalendarMonthOverview.showsBarLane([plain, leave, plain]))
        XCTAssertFalse(CalendarMonthOverview.showsBarLane([]))
    }

    func testADayKnowsTodayItsMonthAndTheDayShown() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        let november = try date(2026, 11, 1, in: calendar)
        let today = CalendarMonthOverview.dayState(now, month: november, selected: now, now: now, calendar: calendar)
        XCTAssertEqual(today, .init(isToday: true, inMonth: true, isSelected: true))
        let outside = CalendarMonthOverview.dayState(try date(2026, 12, 2, in: calendar), month: november, selected: now, now: now, calendar: calendar)
        XCTAssertEqual(outside, .init(isToday: false, inMonth: false, isSelected: false))
        let picked = try date(2026, 11, 20, in: calendar)
        XCTAssertTrue(CalendarMonthOverview.dayState(picked, month: november, selected: picked, now: now, calendar: calendar).isSelected)

        let label = CalendarMonthOverview.label(now, count: 3, state: today, calendar: calendar)
        XCTAssertTrue(label.hasPrefix("Today, "), label)
        XCTAssertTrue(label.hasSuffix(", 3 events"), label)
        XCTAssertTrue(CalendarMonthOverview.label(picked, count: 1, state: .init(isToday: false, inMonth: true, isSelected: true), calendar: calendar).hasSuffix(", 1 event"))
        XCTAssertTrue(CalendarMonthOverview.label(picked, count: 0, state: .init(isToday: false, inMonth: true, isSelected: false), calendar: calendar).hasSuffix(", no events"))
        XCTAssertEqual(CalendarMonthOverview.identifier(now, calendar: calendar), "calendar.overview.day.2026-11-16")
    }

    func testMonthsPageFromTheFirstAndTheKeyboardsDayBringsItsMonth() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Europe/Zurich"))
        let january31 = try date(2027, 1, 31, in: calendar)
        XCTAssertEqual(CalendarMonthOverview.firstOfMonth(january31, calendar: calendar), try date(2027, 1, 1, in: calendar))
        let february = try XCTUnwrap(CalendarMonthOverview.month(january31, by: 1, calendar: calendar))
        XCTAssertEqual(february, try date(2027, 2, 1, in: calendar))
        XCTAssertEqual(CalendarMonthOverview.month(february, by: -2, calendar: calendar), try date(2026, 12, 1, in: calendar))
        XCTAssertNil(CalendarMonthOverview.month(following: try date(2027, 2, 28, in: calendar), shown: february, calendar: calendar))
        XCTAssertEqual(CalendarMonthOverview.month(following: try date(2027, 3, 1, in: calendar), shown: february, calendar: calendar), try date(2027, 3, 1, in: calendar))
    }
}

/// A Work and a Personal calendar with fixed events around March 2027 and November 2026; it keeps every request.
actor OverviewEventsService: CalendarServing {
    var requests: [NodeCalendarWindowRequest] = []
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.caldav], enabled: true, google: .init(clientID: "client")) }
    func connections() async throws -> [NodeCalendarConnection] {
        [.init(id: "caldav", generation: 1, kind: .caldav, sendingMailbox: "mail", attendeeAddress: "me@example.test", delivery: .email, enabled: true, calendars: [
            .init(id: "work", name: "Work", color: "#4A78DF", timezone: "Europe/Zurich", writable: true, scheduling: false),
            .init(id: "personal", name: "Personal", color: "#488A78", timezone: "Europe/Zurich", writable: true, scheduling: false),
        ])]
    }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        requests.append(request)
        let formatter = ISO8601DateFormatter()
        guard let start = formatter.date(from: request.window.start), let end = formatter.date(from: request.window.end) else { return .init(events: [], window: request.window, coverage: "complete", refreshedAt: "", failures: [:], nextCursor: "") }
        let events = Self.events.filter { event in
            guard let from = Self.instant(event.start), let to = Self.instant(event.end) else { return false }
            return from < end && to > start
        }
        return .init(events: events, window: request.window, coverage: "complete", refreshedAt: request.window.start, failures: [:], nextCursor: "")
    }
    private static func instant(_ time: NodeCalendarTime) -> Date? {
        time.kind == .date ? ISO8601DateFormatter().date(from: time.value + "T00:00:00Z") : ISO8601DateFormatter().date(from: time.value)
    }
    static let events: [NodeCalendarEvent] = [
        event("m1", "2027-03-10T08:00:00Z", "2027-03-10T09:00:00Z"),
        event("m3", "2027-03-10T12:00:00Z", "2027-03-10T13:00:00Z"),
        event("m2", "2027-03-10T10:00:00Z", "2027-03-10T11:00:00Z"),
        event("m4", "2027-03-10T14:00:00Z", "2027-03-10T15:00:00Z"),
        event("trip", "2027-03-08", "2027-03-13", allDay: true),
        event("personal-1", "2027-03-11T08:00:00Z", "2027-03-11T09:00:00Z", calendar: "personal"),
        event("declined", "2027-03-12T08:00:00Z", "2027-03-12T09:00:00Z", response: .declined),
        event("november", "2026-11-18T08:00:00Z", "2026-11-18T09:00:00Z"),
    ]
    private static func event(_ id: String, _ start: String, _ end: String, allDay: Bool = false, calendar: String = "work", response: NodeCalendarParticipation = .accepted) -> NodeCalendarEvent {
        NodeCalendarEvent(id: id, connectionID: "caldav", calendarID: calendar, recurrenceID: "", organizer: "", revision: "1", sequence: 0, stamp: "", title: id, location: "", notes: "", start: .init(kind: allDay ? .date : .dateTime, value: start, timezone: allDay ? "Europe/Zurich" : "UTC"), end: .init(kind: allDay ? .date : .dateTime, value: end, timezone: allDay ? "Europe/Zurich" : "UTC"), recurring: false, cancelled: false, attendeeAddress: "", response: response, canEditOccurrence: false, canEditSeries: false, canRespond: false, disabledReason: "", threadID: "", messageID: "", providerLink: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

#if os(macOS)
import AppKit
import SwiftUI
@_spi(DesignPreview) import PlainpostUI

/// The Mac's title popover: the same card, paged and picked from with the keyboard's accessibility, and drawn in light
/// and dark (`PLAINPOST_DESIGN_SNAPSHOT_DIR`).
@MainActor
final class CalendarMonthOverviewMacTests: XCTestCase {
    func testTheTitlesPopoverPagesAndShowsTheDayPicked() async throws {
        let model = CalendarDesignPreview.model(scenario: "busy")
        let hosted = AcceptanceHost(CalendarWeekView(model: model), size: NSSize(width: 1100, height: 700))
        defer { hosted.close(); model.stop() }
        let titled = await hosted.waitFor { _ in hosted.element(identifier: "calendar.title") != nil }
        XCTAssertTrue(titled, hosted.axDump().joined(separator: "\n"))
        try await hosted.press(identifier: "calendar.title")
        let today = await hosted.waitFor { _ in
            hosted.element(identifier: "calendar.overview.day.2026-09-16").flatMap(HostedAX.label)?.hasPrefix("Today, " + CalendarText.day(model.now, calendar: model.calendar)) == true
        }
        XCTAssertTrue(today, hosted.axDump().joined(separator: "\n"))
        try await hosted.press(identifier: "calendar.overview.next")
        let counted = await hosted.waitFor { _ in
            guard let label = hosted.element(identifier: "calendar.overview.day.2026-10-14").flatMap(HostedAX.label) else { return false }
            return label.hasSuffix(" events") && !label.hasSuffix("no events")
        }
        XCTAssertTrue(counted, "October read for the card: \(hosted.axDump().joined(separator: "\n"))")
        try await hosted.press(identifier: "calendar.overview.day.2026-10-14")
        let closed = await hosted.waitFor { _ in hosted.element(identifier: "calendar.overview") == nil }
        XCTAssertTrue(closed, hosted.axDump().joined(separator: "\n"))
        let parts = model.calendar.dateComponents([.year, .month, .day], from: model.selectedDate)
        XCTAssertEqual([parts.year, parts.month, parts.day], [2026, 10, 14], "the week on screen moved to the day")
    }

    func testPopoverSnapshots() async throws {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_DESIGN_SNAPSHOT_DIR"], !path.isEmpty else {
            throw XCTSkip("Set PLAINPOST_DESIGN_SNAPSHOT_DIR to render the month overview popover.")
        }
        let directory = URL(fileURLWithPath: path, isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        for dark in [false, true] {
            let model = CalendarDesignPreview.model(scenario: "busy")
            await model.load(refresh: true)
            await model.readOverview(around: model.selectedDate)
            let hosting = NSHostingView(rootView: CalendarMonthOverviewCard(model: model, floats: false) {}
                .background(.background)
                .environment(\.colorScheme, dark ? .dark : .light))
            hosting.appearance = NSAppearance(named: dark ? .darkAqua : .aqua)
            let size = hosting.fittingSize
            hosting.frame = NSRect(origin: .zero, size: size)
            let window = NSWindow(contentRect: NSRect(origin: NSPoint(x: -30_000, y: -30_000), size: size), styleMask: [.borderless], backing: .buffered, defer: false)
            window.isReleasedWhenClosed = false
            window.appearance = hosting.appearance
            window.contentView = hosting
            window.orderFrontRegardless()
            defer { window.orderOut(nil); model.stop() }
            for _ in 0..<40 {
                try await Task.sleep(for: .milliseconds(25))
                hosting.layoutSubtreeIfNeeded()
            }
            hosting.displayIfNeeded()
            let bitmap = try XCTUnwrap(hosting.bitmapImageRepForCachingDisplay(in: hosting.bounds))
            hosting.cacheDisplay(in: hosting.bounds, to: bitmap)
            try XCTUnwrap(bitmap.representation(using: .png, properties: [:])).write(to: directory.appendingPathComponent("mac-overview-\(dark ? "dark" : "light").png"))
        }
    }
}
#endif
