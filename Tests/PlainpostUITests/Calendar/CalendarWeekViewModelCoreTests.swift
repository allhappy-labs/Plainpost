import XCTest
@testable import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import PlainpostDB
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

/// The week on the core (P7-u1): the merged window and its resolved instants, the subscription, the re-query on
/// `calendarChanged`, and the minute's tick that only rolls the day over (decision 9). Both apps' week is this model.
@MainActor
final class CalendarWeekViewModelCoreTests: XCTestCase {
    /// A scripted core: answers the calendar's requests and counts them.
    final class Core: @unchecked Sendable {
        private let lock = NSLock()
        private var log: [CoreAPIV1.Request] = []
        var requests: [CoreAPIV1.Request] { lock.withLock { log } }
        func count(_ kind: String) -> Int { requests.filter { Self.kind($0) == kind }.count }

        static func kind(_ request: CoreAPIV1.Request) -> String {
            switch request {
            case .calendarWindow: "window"
            case .calendarRefresh: "refresh"
            case .calendarConnections: "connections"
            case .calendarCapabilities: "capabilities"
            default: "other"
            }
        }

        func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
            lock.withLock { log.append(request) }
            switch request {
            case .calendarCapabilities:
                return .init(ok: true, result: .calendarCapabilitiesResult(.init(enabled: true, version: 1, providers: [.caldav], google: .init(configured: false))))
            case .calendarConnections(let read):
                return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                    .init(accountID: $0, route: .node, connections: $0 == "acc_a" ? [Self.connection] : [])
                })))
            case .calendarRefresh(let refresh):
                return .init(ok: true, result: .calendarRefreshResult(.init(accounts: refresh.accountIDs.map { .init(accountID: $0, route: .node, stale: false) })))
            case .calendarWindow(let read):
                return .init(ok: true, result: .calendarWindowResult(.init(
                    events: [.init(accountID: "acc_a", color: "#3366ff", startInstant: Self.start, endInstant: Self.start + 3_600_000, event: Self.event)],
                    accounts: read.accountIDs.map { .init(accountID: $0, route: .node, stale: false, coverage: "complete") })))
            default:
                return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
            }
        }

        /// 2026-09-16 13:07 UTC: an instant no rule would give the event's wall time, so drawing it proves the
        /// window's times were used as they came.
        static let start = 1_789_564_020_000
        static let connection = CoreAPIV1.CalendarWireConnection(
            id: "conn1", generation: 1, kind: .caldav, sendingMailbox: "box", attendeeAddress: "me@example.com", delivery: .caldavServer, enabled: true,
            calendars: [.init(id: "work", name: "Work", color: "#3366ff", timezone: "UTC", writable: true, scheduling: false, meet: false)])
        static let event = CoreAPIV1.CalendarWireEvent(
            id: "e1", revision: "r1", sequence: 0, stamp: "", title: "Planning", location: "", notes: "",
            start: .init(kind: .dateTime, value: "2026-09-16T10:00:00", timezone: "UTC"),
            end: .init(kind: .dateTime, value: "2026-09-16T11:00:00", timezone: "UTC"),
            recurring: false, cancelled: false, attendeeAddress: "", response: nil, canEditOccurrence: false, canEditSeries: false, canRespond: false,
            disabledReason: "", threadID: "", messageID: "", providerLink: "", connectionID: "conn1", calendarID: "work", recurrenceID: "", organizer: "", conferenceURL: "")
    }

    private let noon = ISO8601DateFormatter().date(from: "2026-09-16T12:00:00Z")!

    private func merged(_ core: Core) async -> (CoreCalendarService, CoreMergedCalendar) {
        let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
        return (service, await service.merged(accountIDs: ["acc_a", "acc_b"]))
    }

    private func utcModel(_ calendar: any CalendarServing, clock: @escaping () -> Date) -> CalendarWeekViewModel {
        let model = CalendarWeekViewModel(service: calendar, clock: clock)
        model.timezoneID = "UTC"
        return model
    }

    func testTheWeekDrawsTheCoresMergedWindowByItsInstants() async throws {
        let core = Core()
        let (_, calendar) = await merged(core)
        let model = utcModel(calendar, clock: { self.noon })
        await model.load(refresh: true)
        XCTAssertEqual(model.events.map(\.id), ["e1"])
        let drawn = try XCTUnwrap(model.timedEvents.first)
        XCTAssertEqual(drawn.start, Date(timeIntervalSince1970: Double(Core.start) / 1000), "the window's instant, not one resolved again")
        let refreshes = core.requests.compactMap { if case .calendarRefresh(let refresh) = $0 { refresh } else { nil } }
        XCTAssertEqual(refreshes.first?.subscribe, true, "a shown window is subscribed")
        XCTAssertEqual(refreshes.first?.accountIDs, ["acc_a", "acc_b"], "one merged week")
        model.stop()
    }

    /// `calendarChanged{window}` re-reads the window (a local read, no refresh); the poll is gone.
    func testAWindowChangeIsReadAgainWithoutARefresh() async throws {
        let core = Core()
        let (service, calendar) = await merged(core)
        let model = utcModel(calendar, clock: { self.noon })
        await model.start()
        await model.waitForPrefetch()
        let windows = core.count("window"), refreshes = core.count("refresh")
        service.coreEvent(.calendarChanged(.init(accountID: "acc_a", scope: .window)))
        for _ in 0..<500 where core.count("window") == windows { try await Task.sleep(for: .milliseconds(2)) }
        XCTAssertGreaterThan(core.count("window"), windows)
        XCTAssertEqual(core.count("refresh"), refreshes, "a change is read, not fetched")
        service.coreEvent(.calendarChanged(.init(accountID: "other", scope: .window)))
        try await Task.sleep(for: .milliseconds(50))
        let after = core.count("window")
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(core.count("window"), after, "another account's change isn't this week's")
        model.stop()
    }

    /// A change that arrives while a week move's refresh is on its way never replaces it (review: the refresh, and so
    /// the subscription, would be lost); the week reads once more after.
    func testAChangeNeverCancelsARefreshOnItsWay() async throws {
        let core = Core()
        let gate = AsyncStream<Void>.makeStream(), held = AsyncStream<Void>.makeStream()
        let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { request in
            if case .calendarRefresh = request {
                held.continuation.yield()
                for await _ in gate.stream { break }
            }
            return core.answer(request)
        }))
        let calendar = await service.merged(accountIDs: ["acc_a"])
        let model = utcModel(calendar, clock: { self.noon })
        let starting = Task { await model.start() }
        for await _ in held.stream { break }
        service.coreEvent(.calendarChanged(.init(accountID: "acc_a", scope: .window)))
        try await Task.sleep(for: .milliseconds(100))
        let windowsWhileHeld = core.count("window")
        XCTAssertEqual(windowsWhileHeld, 1, "only the local first paint: the change didn't replace the refresh")
        gate.continuation.yield()
        await starting.value
        XCTAssertNotNil(model.snapshot)
        for _ in 0..<500 where core.count("window") < windowsWhileHeld + 2 { try await Task.sleep(for: .milliseconds(2)) }
        XCTAssertGreaterThanOrEqual(core.count("window"), windowsWhileHeld + 2, "the refreshed read, then the change's read")
        model.stop()
    }

    /// The first week after the switch shows the calendars the user chose before it (the settings merge runs before the
    /// week reads; review: its first load had written over them).
    func testTheFirstWeekKeepsTheChoicesMadeBeforeTheSwitch() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        try CalendarSnapshotCache(accountID: "membership", appDataRoot: root)
            .saveSettings(.init(timezoneID: "Asia/Tokyo", visibleCalendarIDs: [], showDeclined: true, knownCalendarIDs: ["work"]))
        let core = Core()
        let (_, calendar) = await merged(core)
        let files = CalendarDeviceFiles(appDataRoot: root)
        let model = CalendarWeekViewModel(service: calendar, clock: { self.noon }, files: files)
        XCTAssertEqual(model.timezoneID, "Asia/Tokyo")
        await model.load(refresh: true)
        XCTAssertTrue(model.visibleCalendarIDs.isEmpty, "the hidden calendar stays hidden")
        XCTAssertTrue(model.showDeclined)
        XCTAssertEqual(files.loadViewSettings()?.visible, [])
        model.stop()
    }

    /// The minute's tick asks nothing within the day; past midnight the calendar shows the new day; it renews the
    /// subscription before the core's 15-minute lease ends.
    func testTheMinuteTickOnlyRollsTheDayOverAndRenews() async throws {
        let core = Core()
        let (_, calendar) = await merged(core)
        var now = noon
        let model = utcModel(calendar, clock: { now })
        await model.start()
        await model.waitForPrefetch()
        let requests = core.requests.count

        now = noon.addingTimeInterval(60)
        await model.minuteTick()
        XCTAssertEqual(core.requests.count, requests, "a minute within the day asks nothing")

        now = noon.addingTimeInterval(CalendarWeekViewModel.subscriptionRenewal)
        await model.minuteTick()
        XCTAssertGreaterThan(core.count("refresh"), 1, "the lease is renewed")

        // Left open across midnight: within a minute it shows the new day.
        let midnight = ISO8601DateFormatter().date(from: "2026-09-17T00:00:30Z")!
        now = midnight
        await model.minuteTick()
        XCTAssertTrue(model.calendar.isDate(model.selectedDate, inSameDayAs: midnight))
        model.stop()
    }

    /// Both apps hear the writer core's `CalendarChanged` as a `CoreChangeSignal` (the iPhone's engine posts it in
    /// process, the Mac service across processes): the device account hands it to the calendar service.
    func testTheCoresCalendarChangesReachTheService() async throws {
        let center = NotificationCenter()
        let service = CoreCalendarService(transport: .init(call: { Core().answer($0) }, submit: { Core().answer($0) }))
        let token = DeviceAccountModel.forwardCalendarChanges(to: service, center: center)
        defer { center.removeObserver(token) }
        var changes = await service.changes().makeAsyncIterator()
        CoreChangeSignal.post(.calendarChanged(accountID: "acc", scope: "window", operationIDs: []), to: center)
        let change = await changes.next()
        XCTAssertEqual(change, CoreCalendarChange(accountID: "acc", scope: .window))
    }

    func testRemovingTheRepresentativeRebuildsTheCalendar() async throws {
        actor Catalog {
            var ids = ["acc_a", "acc_b"]
            func removeFirst() { ids.removeFirst() }
            func answer() -> CoreAPIV1.ResponseEnvelope {
                .init(ok: true, result: .mailSourcesResult(.init(sources: ids.map {
                    .init(accountID: $0, source: "node_backed", mode: "node", nodeID: "node", generation: 1)
                })))
            }
        }
        let catalog = Catalog()
        let service = CoreCalendarService(transport: .init(call: { _ in await catalog.answer() }, submit: { _ in await catalog.answer() }))
        let device = DeviceAccountModel(isNodeAccount: true,
            calendarAuthorityFactory: { try await DeviceAccountModel.coreCalendar(service) }, calendarService: service)
        await device.prepareCalendarAuthority()
        XCTAssertEqual(device.calendarAuthority?.accountID, "acc_a")
        await catalog.removeFirst()
        await device.prepareCalendarAuthority()
        XCTAssertEqual(device.calendarAuthority?.accountID, "acc_b")
        XCTAssertEqual((device.calendarAuthority as? CoreMergedCalendar)?.accountIDs, ["acc_b"])
    }

    func testStoreResetInvalidatesCalendarAccountsOnBothApps() async throws {
        let center = NotificationCenter()
        let service = CoreCalendarService(transport: .init(call: { Core().answer($0) }, submit: { Core().answer($0) }))
        let token = DeviceAccountModel.forwardCalendarChanges(to: service, center: center)
        defer { center.removeObserver(token) }
        let old = await service.account("acc")
        var changes = await service.changes().makeAsyncIterator()
        CoreChangeSignal.post(.storeReset, to: center)
        // The following event is a barrier in the service's single ordered consumer.
        CoreChangeSignal.post(.calendarChanged(accountID: "acc", scope: "window", operationIDs: []), to: center)
        _ = await changes.next()
        let fresh = await service.account("acc")
        XCTAssertFalse(old === fresh)
        do {
            _ = try await old.connections()
            XCTFail("a pre-reset account must reject reads")
        } catch is CancellationError {} catch { XCTFail("unexpected error: \(error)") }
    }

    /// A view's settings are the device's, keyed by (account, calendar); another account's saved keys stay.
    func testViewSettingsKeyOnTheAccountAndKeepOtherAccounts() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let elsewhere = CalendarKey(accountID: "acc_z", calendarID: "z")
        try files.saveViewSettings(.init(timezoneID: "UTC", showDeclined: false, visible: [elsewhere], known: [elsewhere]))
        let core = Core()
        let (_, calendar) = await merged(core)
        let model = CalendarWeekViewModel(service: calendar, clock: { self.noon }, files: files)
        XCTAssertTrue(model.visibleCalendarIDs.isEmpty, "another account's calendars aren't this week's")
        await model.load(refresh: true)
        let saved = try XCTUnwrap(files.loadViewSettings())
        XCTAssertEqual(saved.visible, [elsewhere, CalendarKey(accountID: "acc_a", calendarID: "work")])
        model.stop()
    }
}
