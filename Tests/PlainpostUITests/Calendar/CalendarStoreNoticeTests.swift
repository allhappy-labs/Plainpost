#if os(macOS)
import AppKit
#endif
import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes
import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

/// The device calendar file's state (R7, `CalendarAccessResult.store`), one model for both apps: a restore under way
/// (no Connect offered meanwhile), a restore given up on (until closed, by its file), deleted accounts a kept file still
/// holds. Read through the production `CoreMergedCalendar` over a scripted core, as the core answers since R7 round 3:
/// on every account's `CalendarAccess`, whatever its route.
private let directAccount = "acc_direct"
private let nodeAccount = "acc_node"

@MainActor
final class CalendarStoreNoticeTests: XCTestCase {
    private static let direct = directAccount
    private static let node = nodeAccount

    /// A scripted core whose accounts all report the device file's `store` on `CalendarAccess` (core/ffi
    /// calendar_store_state.go). `nodeEnabled` false: the Node offers no Calendar.
    private final class Core: @unchecked Sendable {
        private let lock = NSLock()
        private var state: CoreAPIV1.CalendarStoreState?
        private var connections: [CoreAPIV1.CalendarWireConnection] = []
        private let nodeEnabled: Bool
        /// How `CalendarAccess` can't say the file's state: a failed call, or unavailable with no state (a reset's swap).
        enum AccessFailure { case error, unavailable }
        private var accessFailure: AccessFailure?
        func failAccess(_ failure: AccessFailure?) { lock.withLock { accessFailure = failure } }
        init(_ state: CoreAPIV1.CalendarStoreState?, nodeEnabled: Bool = true) { self.state = state; self.nodeEnabled = nodeEnabled }
        func set(_ state: CoreAPIV1.CalendarStoreState?) { lock.withLock { self.state = state } }
        func setConnections(_ list: [CoreAPIV1.CalendarWireConnection]) { lock.withLock { connections = list } }

        private var accessCount = 0
        var accessReads: Int { lock.withLock { accessCount } }

        func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
            lock.withLock {
                switch request {
                case .calendarAccess(let read):
                    accessCount += 1
                    let route: CoreAPIV1.CalendarRoute = read.accountID == nodeAccount ? .node : .direct
                    switch accessFailure {
                    case .error: return .init(ok: false, error: .init(code: .invalidRequest, message: "store resetting"))
                    case .unavailable:
                        return .init(ok: true, result: .calendarAccessResult(.init(accountID: read.accountID, route: route, state: .unavailable)))
                    case nil: break
                    }
                    return .init(ok: true, result: .calendarAccessResult(.init(
                        accountID: read.accountID, route: route, state: .connect, store: state)))
                case .calendarCapabilities:
                    return .init(ok: true, result: .calendarCapabilitiesResult(.init(
                        enabled: nodeEnabled, version: 1, providers: [.caldav], google: .init(configured: false))))
                case .calendarConnections(let read):
                    return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                        .init(accountID: $0, route: $0 == nodeAccount ? .node : .direct,
                              connections: $0 == directAccount ? connections : [])
                    })))
                case .calendarRefresh(let refresh):
                    return .init(ok: true, result: .calendarRefreshResult(.init(accounts: refresh.accountIDs.map {
                        .init(accountID: $0, route: .direct, stale: false)
                    })))
                case .calendarWindow(let read):
                    return .init(ok: true, result: .calendarWindowResult(.init(events: [], accounts: read.accountIDs.map {
                        .init(accountID: $0, route: .direct, stale: false, coverage: "complete")
                    })))
                default:
                    return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
                }
            }
        }
    }

    private func connection(writable: Bool = true) -> CoreAPIV1.CalendarWireConnection {
        .init(id: "conn-a", generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "", delivery: .caldavServer, enabled: true,
              calendars: [.init(id: "work", name: "Work", color: "#000000", timezone: "UTC", writable: writable, scheduling: false, meet: false)])
    }

    private func calendar(_ core: Core, routes: [CoreAPIV1.CalendarRoute] = [.direct]) async -> CoreMergedCalendar {
        await calendarAndService(core, routes: routes).calendar
    }

    private func calendarAndService(
        _ core: Core, routes: [CoreAPIV1.CalendarRoute] = [.direct]
    ) async -> (calendar: CoreMergedCalendar, service: CoreCalendarService) {
        let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
        let calendar = await service.merged(accounts: routes.map { .init(accountID: $0 == .node ? Self.node : Self.direct, route: $0) })
        return (calendar, service)
    }

    private func dismissals() -> CalendarStoreNoticeDismissals {
        let suite = "calendar-store-notice-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        addTeardownBlock { defaults.removePersistentDomain(forName: suite) }
        return CalendarStoreNoticeDismissals(defaults: defaults)
    }

    private static let failedFile = "core-calendar.sqlite.failed-1794560400"

    // MARK: The notices

    func testEachStateIsItsNoticeMostPressingFirst() {
        XCTAssertEqual(CalendarStoreNotice.notices(for: nil, dismissed: []), [])
        XCTAssertEqual(CalendarStoreNotice.notices(for: .init(carryOverPending: false), dismissed: []), [])
        // An older file given up on and a newer one waiting (the core's walk stops at a failure): while the newer one is
        // restored, "reconnect" isn't said beside "nothing to set up again" (no setup is offered meanwhile).
        let all = CoreAPIV1.CalendarStoreState(carryOverPending: true, carryOverFailedFile: Self.failedFile, unerasedAccounts: 2)
        XCTAssertEqual(CalendarStoreNotice.notices(for: all, dismissed: []), [.restoring, .unerasedAccounts(2)])
        let ended = CoreAPIV1.CalendarStoreState(carryOverPending: false, carryOverFailedFile: Self.failedFile, unerasedAccounts: 2)
        XCTAssertEqual(CalendarStoreNotice.notices(for: ended, dismissed: []), [.restoreFailed(file: Self.failedFile), .unerasedAccounts(2)],
                       "once the restore ends, the one given up on shows")
        XCTAssertEqual(CalendarStoreNotice.notices(for: ended, dismissed: [Self.failedFile]), [.unerasedAccounts(2)],
                       "a closed failed restore doesn't come back for its file")
        let newer = CoreAPIV1.CalendarStoreState(carryOverPending: false, carryOverFailedFile: Self.failedFile + "9")
        XCTAssertEqual(CalendarStoreNotice.notices(for: newer, dismissed: [Self.failedFile]), [.restoreFailed(file: Self.failedFile + "9")],
                       "another failed file is a new notice")
    }

    func testTheWordsAndWhichCanBeClosed() {
        XCTAssertEqual(CalendarStoreNotice.restoring.title, "Calendar data is being restored")
        XCTAssertFalse(CalendarStoreNotice.restoring.isDismissable)
        let failed = CalendarStoreNotice.restoreFailed(file: Self.failedFile)
        XCTAssertEqual(failed.title, "Calendar data couldn’t be restored")
        XCTAssertTrue(failed.message.contains("Reconnect your calendar in Settings › Calendars"))
        XCTAssertEqual(failed.message(inSettings: true), "Reconnect your calendar. The old calendar file is kept for support.",
                       "Settings › Calendars doesn't send the user to itself")
        XCTAssertEqual(CalendarStoreNotice.restoring.message(inSettings: true), CalendarStoreNotice.restoringMessage)
        XCTAssertTrue(failed.isDismissable)
        XCTAssertEqual(CalendarStoreNotice.unerasedAccounts(1).title, "A deleted account’s calendar data is still on this device")
        XCTAssertEqual(CalendarStoreNotice.unerasedAccounts(3).title, "3 deleted accounts’ calendar data is still on this device")
        XCTAssertTrue(CalendarStoreNotice.unerasedAccounts(1).message.contains("each time it starts"))
        XCTAssertFalse(CalendarStoreNotice.unerasedAccounts(1).isDismissable)
        XCTAssertFalse(CalendarStoreNotice.unerasedAccounts(1).showsOverWeek, "Settings only")
    }

    func testAClosedFailedRestoreIsRememberedByItsFile() {
        let store = dismissals()
        store.dismiss(.restoring)
        XCTAssertEqual(store.dismissed, [], "only a failed restore can be closed")
        store.dismiss(.restoreFailed(file: Self.failedFile))
        store.dismiss(.restoreFailed(file: Self.failedFile))
        XCTAssertEqual(store.dismissed, [Self.failedFile])
    }

    // MARK: Reading it

    /// One call, whatever the account's route: a device whose last Direct account went still hears it.
    func testTheStateIsReadFromAnyAccountInOneCall() async {
        let state = CoreAPIV1.CalendarStoreState(carryOverPending: true)
        let core = Core(state)
        let read = await CalendarStoreNotice.read(await calendar(core, routes: [.node, .direct])).state
        XCTAssertEqual(read, state)
        XCTAssertEqual(core.accessReads, 1)
        let nodeOnly = await CalendarStoreNotice.read(await calendar(Core(.init(carryOverPending: false, unerasedAccounts: 1)), routes: [.node])).state
        XCTAssertEqual(nodeOnly?.unerasedAccounts, 1, "no Direct account left: the device file still speaks")
        let nothing = await CalendarStoreNotice.read(await calendar(Core(nil)))
        XCTAssertEqual(nothing, .state(nil))
        let none = await CalendarStoreNotice.read(nil)
        XCTAssertEqual(none, .state(nil))
        // Couldn't be read: a failed call, or an unavailable answer with no state (a storage reset's swap).
        let failing = Core(state)
        failing.failAccess(.error)
        let failed = await CalendarStoreNotice.read(await calendar(failing))
        XCTAssertEqual(failed, .unreadable)
        failing.failAccess(.unavailable)
        let unavailable = await CalendarStoreNotice.read(await calendar(failing))
        XCTAssertEqual(unavailable, .unreadable)
    }

    /// A read that fails mid-restore isn't the restore ending: the week, Settings and the entry points keep saying it
    /// (no Connect offered, Settings' tick goes on), until a read says otherwise.
    func testAFailedReadKeepsTheRestoreShowing() async {
        let core = Core(.init(carryOverPending: true))
        let calendar = await calendar(core)
        let week = CalendarWeekViewModel(service: calendar, clock: Date.init, files: nil)
        week.storeDismissals = dismissals()
        let settings = CalendarSettingsModel(service: calendar)
        settings.storeDismissals = dismissals()
        await week.refreshStoreState()
        await settings.load()
        let probe = await CalendarAccessProbe.read(calendar, cache: nil, previous: nil, isGoogleAccount: nil)
        XCTAssertEqual(week.storeNotices, [.restoring])
        XCTAssertTrue(settings.isRestoring)
        XCTAssertTrue(probe.storeRestoring)

        for failure in [Core.AccessFailure.error, .unavailable] {
            core.failAccess(failure)
            await week.refreshStoreState()
            await settings.refreshStoreState()
            await settings.storeTick()
            let again = await CalendarAccessProbe.read(
                calendar, cache: nil, previous: probe.connections, wasRestoring: probe.storeRestoring, isGoogleAccount: nil)
            XCTAssertEqual(week.storeNotices, [.restoring], "\(failure)")
            XCTAssertTrue(settings.isRestoring, "\(failure)")
            XCTAssertTrue(again.storeRestoring, "\(failure)")
            XCTAssertEqual(again.route(authority: calendar, isMember: false), .restoring, "no Connect mid-restore")
        }
        core.failAccess(nil)
        core.set(nil)
        await week.refreshStoreState()
        await settings.storeTick()
        XCTAssertEqual(week.storeNotices, [])
        XCTAssertFalse(settings.isRestoring, "a read that works ends it")
    }

    // MARK: Where it shows

    /// While the calendars are being restored, Calendar's entry points don't ask to connect one; Ask Mail's route too.
    func testARestoreReplacesConnectWithRestoring() {
        func route(restoring: Bool, direct: Bool = true, writable: Bool = false) -> CalendarAccessRoute {
            let connections: [NodeCalendarConnection] = writable ? [.init(
                id: "c", generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "", delivery: .caldavServer, enabled: true,
                calendars: [.init(id: "cal", name: "Work", color: "#000000", timezone: "UTC", writable: true, scheduling: false, meet: false)])] : []
            return CalendarAccessRoute.resolve(
                hasAuthority: true, isMember: false, availability: .enabled, connections: connections,
                hasDirectAccount: direct, googleAccessNeeded: true, storeRestoring: restoring)
        }
        XCTAssertEqual(route(restoring: true), .restoring)
        XCTAssertEqual(route(restoring: true, writable: true), .ready, "a restored calendar is ready")
        XCTAssertEqual(route(restoring: false), .needsCalendarAccess)
        XCTAssertEqual(route(restoring: true, direct: false), .connectCalendar, "the Node's calendar is no device file")
        let copy = CalendarAccessCopy(route: .restoring)
        XCTAssertEqual(copy?.title, CalendarStoreNotice.restoringTitle)
        XCTAssertFalse(copy?.actions.contains(.connect) ?? true)
        XCTAssertFalse(CalendarAccessRoute.restoring.replacesWeek)
    }

    /// The probe both apps' entry points route on (the Mac's root view and `MobileCalendarAccess` only hold it) reads the
    /// restore and routes on it.
    func testTheSharedProbeReadsTheRestoreAndRoutesOnIt() async {
        let core = Core(.init(carryOverPending: true))
        let calendar = await calendar(core)
        let restoring = await CalendarAccessProbe.read(calendar, cache: nil, previous: nil, isGoogleAccount: nil)
        XCTAssertTrue(restoring.storeRestoring)
        XCTAssertEqual(restoring.connections?.isEmpty, true)
        XCTAssertEqual(restoring.route(authority: calendar, isMember: false), .restoring)
        core.set(nil)
        let done = await CalendarAccessProbe.read(calendar, cache: nil, previous: restoring.connections, isGoogleAccount: nil)
        XCTAssertFalse(done.storeRestoring)
        XCTAssertEqual(done.route(authority: calendar, isMember: false), .connectCalendar)
        core.setConnections([connection()])
        let restored = await CalendarAccessProbe.read(calendar, cache: nil, previous: nil, isGoogleAccount: nil)
        XCTAssertEqual(restored.route(authority: calendar, isMember: false), .ready)
        let none = await CalendarAccessProbe.read(nil, cache: nil, previous: nil, isGoogleAccount: nil)
        XCTAssertNil(none.connections)
        XCTAssertEqual(none.route(authority: nil, isMember: false), .needsSync)
    }

    /// Ask Mail's "Add to Calendar" doesn't send the event to Apple Calendar while the device's own calendars come back.
    func testAskMailSaysTheRestoreRatherThanAppleCalendar() async {
        let core = Core(.init(carryOverPending: true))
        let calendar = await calendar(core)
        let records = TransientCalendarRecords()
        let coordinator = CalendarCreateCoordinator(service: calendar, stores: CalendarRecordStores(preferences: records, links: records))
        let writer = PlainpostCalendarAskMailWriter(service: calendar, coordinator: coordinator)
        guard case let .unavailable(message) = await writer.target() else { return XCTFail("not unavailable while restoring") }
        XCTAssertEqual(message, CalendarStoreNotice.restoring.text)
        core.set(nil)
        guard case .appleCalendar = await writer.target() else { return XCTFail("no calendar once restored with nothing") }
        core.setConnections([connection()])
        guard case let .calendar(chosen, _, _) = await writer.target() else { return XCTFail("the restored calendar") }
        XCTAssertEqual(chosen.id, "work")
    }

    func testTheWeekSaysItAndOffersNoConnectMeanwhile() {
        let restoring = CalendarStatusLine.lines(
            isLoading: false, hasSnapshot: true, error: nil, connectionErrors: [:], notice: nil,
            hasConnections: false, onlyDirect: true, googleAccessNeeded: true,
            storeNotices: [.restoring, .unerasedAccounts(1)])
        XCTAssertEqual(restoring, [.store(.restoring)], "no empty or Allow line, and the leftovers only in Settings")
        let failed = CalendarStatusLine.lines(
            isLoading: false, hasSnapshot: true, error: nil, connectionErrors: [:], notice: nil,
            hasConnections: false, onlyDirect: true, storeNotices: [.restoreFailed(file: Self.failedFile)])
        XCTAssertEqual(failed, [.store(.restoreFailed(file: Self.failedFile)), .empty(onlyDirect: true)],
                       "after a failed restore, connecting again is the way back")
    }

    func testTheWeekModelReadsAndClosesTheNotices() async {
        let core = Core(.init(carryOverPending: false, carryOverFailedFile: Self.failedFile, unerasedAccounts: 1))
        let model = CalendarWeekViewModel(service: await calendar(core), clock: Date.init, files: nil)
        let store = dismissals()
        model.storeDismissals = store
        await model.refreshStoreState()
        XCTAssertEqual(model.storeNotices, [.restoreFailed(file: Self.failedFile)])
        model.dismissStoreNotice(.restoreFailed(file: Self.failedFile))
        XCTAssertEqual(model.storeNotices, [])
        await model.refreshStoreState()
        XCTAssertEqual(model.storeNotices, [], "closed stays closed")
        core.set(.init(carryOverPending: true))
        await model.refreshStoreState()
        XCTAssertEqual(model.storeNotices, [.restoring])
    }

    /// A restore that ends with no connection (nothing for the list to change) stops saying it is under way (R7): the
    /// week reads the file's state as it opens and, while a restore shows, each minute, never on a read that worked.
    func testTheWeekNoticesARestoreThatEndsWithNoConnection() async {
        let core = Core(.init(carryOverPending: true))
        let model = CalendarWeekViewModel(service: await calendar(core), clock: Date.init, files: nil)
        model.storeDismissals = dismissals()
        await model.start()
        defer { model.stop() }
        XCTAssertEqual(model.storeNotices, [.restoring], "read as the calendar opens")
        core.set(nil)
        await model.minuteTick()
        XCTAssertEqual(model.storeNotices, [], "the tick clears it, the connection list unchanged (empty)")
    }

    /// The core announces `calendarChanged{access}` for every account when the file's state changes (core/ffi
    /// calendar_store_state.go); the week re-reads it, and its calendars once the restore ended.
    func testTheWeekRereadsTheStoreOnTheCoresStoreStateAnnouncement() async {
        let core = Core(.init(carryOverPending: true))
        let (calendar, service) = await calendarAndService(core)
        let model = CalendarWeekViewModel(service: calendar, clock: Date.init, files: nil)
        model.storeDismissals = dismissals()
        await model.start()
        defer { model.stop() }
        XCTAssertEqual(model.storeNotices, [.restoring])
        core.set(nil)
        service.coreEvent(.calendarChanged(.init(accountID: Self.direct, scope: .access)))
        let cleared = await eventually(seconds: 5) { model.storeNotices.isEmpty }
        XCTAssertTrue(cleared, "calendarChanged{access} re-reads the store state")
    }

    /// The tick asks only while a restore shows; a window read that works never asks (the week switch stays one call).
    func testTheStoreStateIsReadOnlyWhenItCanMatter() async {
        let core = Core(nil)
        let model = CalendarWeekViewModel(service: await calendar(core), clock: Date.init, files: nil)
        model.storeDismissals = dismissals()
        await model.refreshStoreState()
        let before = core.accessReads
        await model.minuteTick()
        await model.moveWeek(by: 1)
        XCTAssertEqual(core.accessReads, before, "no restore shows: the tick and a week move read no access")
        core.set(.init(carryOverPending: true))
        await model.refreshStoreState()
        core.set(nil)
        await model.minuteTick()
        XCTAssertEqual(model.storeNotices, [])
    }

    func testSettingsSaysEverythingAndOffersNoNewSetupWhileRestoring() async {
        // An older restore given up on beside a newer one waiting: Settings says the restore, not "reconnect".
        let core = Core(.init(carryOverPending: true, carryOverFailedFile: Self.failedFile, unerasedAccounts: 2))
        let model = CalendarSettingsModel(service: await calendar(core))
        model.storeDismissals = dismissals()
        await model.load()
        XCTAssertEqual(model.storeNotices, [.restoring, .unerasedAccounts(2)])
        XCTAssertTrue(model.isRestoring)
        XCTAssertEqual(model.googleAccessNeeded, [])
        core.set(.init(carryOverPending: false, carryOverFailedFile: Self.failedFile))
        await model.load()
        XCTAssertEqual(model.storeNotices, [.restoreFailed(file: Self.failedFile)])
        XCTAssertFalse(model.isRestoring)
        model.dismissStoreNotice(.restoreFailed(file: Self.failedFile))
        await model.load()
        XCTAssertEqual(model.storeNotices, [])
    }

    /// No Direct account left and a Node without Calendar: Settings returns early, and still says what the device file
    /// holds (a deleted account's leftovers), and drops what no longer holds.
    func testSettingsSaysTheFilesStateWithNoDirectAccountLeft() async {
        let core = Core(.init(carryOverPending: false, unerasedAccounts: 1), nodeEnabled: false)
        let model = CalendarSettingsModel(service: await calendar(core, routes: [.node]))
        model.storeDismissals = dismissals()
        await model.load()
        XCTAssertTrue(model.directAccounts.isEmpty)
        XCTAssertEqual(model.storeNotices, [.unerasedAccounts(1)])
        core.set(nil)
        await model.load()
        XCTAssertEqual(model.storeNotices, [], "no stale notice")
    }

    /// Settings follows the core's `calendarChanged{access}` while it shows, and the minute tick while a restore shows;
    /// a restore that ends reads the page again (its calendars are back).
    func testSettingsFollowsTheStoreState() async {
        let core = Core(.init(carryOverPending: true))
        let (calendar, service) = await calendarAndService(core)
        let model = CalendarSettingsModel(service: calendar)
        model.storeDismissals = dismissals()
        await model.load()
        XCTAssertTrue(model.isRestoring)
        let following = Task { await model.followStoreState(tick: .seconds(3_600)) }
        defer { following.cancel() }
        // The page's observer is in place once the stream is: announce until it is heard.
        core.set(.init(carryOverPending: false, carryOverFailedFile: Self.failedFile))
        core.setConnections([connection()])
        let heard = await eventually(seconds: 5) {
            if model.isRestoring { service.coreEvent(.calendarChanged(.init(accountID: Self.direct, scope: .access))) }
            return !model.isRestoring
        }
        XCTAssertTrue(heard, "calendarChanged{access} re-reads the store state")
        let reloaded = await eventually(seconds: 5) { model.connections.count == 1 }
        XCTAssertTrue(reloaded, "the restore's end reads the calendars again")
        XCTAssertEqual(model.storeNotices, [.restoreFailed(file: Self.failedFile)])

        // The tick asks only while a restore shows.
        core.set(.init(carryOverPending: true))
        let before = core.accessReads
        await model.storeTick()
        XCTAssertEqual(core.accessReads, before, "no restore shows: the tick asks nothing")
        await model.refreshStoreState()
        XCTAssertTrue(model.isRestoring)
        core.set(nil)
        await model.storeTick()
        XCTAssertFalse(model.isRestoring)
    }

    /// Closing a failed restore in Settings closes it over an open week (separate models, one dismissal store).
    func testClosingInSettingsClosesItOverTheWeek() async {
        let core = Core(.init(carryOverPending: false, carryOverFailedFile: Self.failedFile))
        let calendar = await calendar(core)
        let store = dismissals()
        let week = CalendarWeekViewModel(service: calendar, clock: Date.init, files: nil)
        week.storeDismissals = store
        let settings = CalendarSettingsModel(service: calendar)
        settings.storeDismissals = store
        await week.refreshStoreState()
        await settings.load()
        XCTAssertEqual(week.storeNotices, [.restoreFailed(file: Self.failedFile)])
        settings.dismissStoreNotice(.restoreFailed(file: Self.failedFile))
        XCTAssertEqual(settings.storeNotices, [])
        XCTAssertEqual(week.storeNotices, [], "the open week follows")
    }

    // MARK: How it looks, on each app

    /// Each notice renders as the strip both apps show (over the week, in Settings › Calendars), with its words; the
    /// picture goes to the run's temporary folder for a look (`calendar-store-notices-<platform>.png`).
    func testTheNoticesRenderOnBothApps() throws {
        let notices: [CalendarStoreNotice] = [.restoring, .restoreFailed(file: Self.failedFile), .unerasedAccounts(1)]
        let view = VStack(spacing: 8) {
            ForEach(notices) { CalendarStoreNoticeStrip(notice: $0) {} }
        }
        .frame(width: 390)
        .padding(12)
        .background(PlainpostTokens.Palette.canvas)
        #if os(macOS)
        let host = NSHostingView(rootView: view)
        host.layoutSubtreeIfNeeded()
        XCTAssertGreaterThan(host.fittingSize.height, 100)
        let platform = "mac"
        #else
        let host = UIHostingController(rootView: view)
        XCTAssertGreaterThan(host.sizeThatFits(in: CGSize(width: 414, height: 2_000)).height, 100)
        let platform = "iphone"
        #endif
        let renderer = ImageRenderer(content: view)
        renderer.scale = 2
        #if os(macOS)
        let image = try XCTUnwrap(renderer.nsImage)
        let png = try XCTUnwrap(NSBitmapImageRep(data: try XCTUnwrap(image.tiffRepresentation))?.representation(using: .png, properties: [:]))
        #else
        let png = try XCTUnwrap(renderer.uiImage?.pngData())
        #endif
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("calendar-store-notices-\(platform).png")
        try png.write(to: url)
        print("calendar store notices rendered: \(url.path)")
    }

    /// Settings › Calendars as each app hosts it, with what the file says after a restore was given up on (a deleted
    /// account's leftovers too): `calendar-store-settings-<platform>.png` in the run's temporary folder.
    func testSettingsWithTheNoticesRendersOnBothApps() async throws {
        let core = Core(.init(carryOverPending: false, carryOverFailedFile: Self.failedFile, unerasedAccounts: 1))
        let model = CalendarSettingsModel(service: await calendar(core), accountNames: [Self.direct: "me@example.test"])
        model.storeDismissals = dismissals()
        await model.load()
        XCTAssertEqual(model.storeNotices, [.restoreFailed(file: Self.failedFile), .unerasedAccounts(1)])
        let view = CalendarSettingsView(model: model).background(PlainpostTokens.Palette.canvas)
        #if os(macOS)
        let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 760, height: 720), styleMask: [.titled], backing: .buffered, defer: false)
        let host = NSHostingView(rootView: view)
        window.contentView = host
        window.layoutIfNeeded()
        try await Task.sleep(for: .milliseconds(300))
        host.layoutSubtreeIfNeeded()
        let rep = try XCTUnwrap(host.bitmapImageRepForCachingDisplay(in: host.bounds))
        host.cacheDisplay(in: host.bounds, to: rep)
        let png = try XCTUnwrap(rep.representation(using: .png, properties: [:]))
        let platform = "mac"
        #else
        // A hostless test bundle may have no scene: the layer renders without one.
        let scene = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first
        let window = scene.map { UIWindow(windowScene: $0) } ?? UIWindow()
        window.frame = CGRect(x: 0, y: 0, width: 393, height: 852)
        let host = UIHostingController(rootView: NavigationStack { view })
        window.rootViewController = host
        window.makeKeyAndVisible()
        try await Task.sleep(for: .milliseconds(300))
        host.view.layoutIfNeeded()
        let png = UIGraphicsImageRenderer(bounds: host.view.bounds).pngData { context in
            host.view.layer.render(in: context.cgContext)
        }
        let platform = "iphone"
        #endif
        XCTAssertGreaterThan(png.count, 10_000, "an empty capture")
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("calendar-store-settings-\(platform).png")
        try png.write(to: url)
        print("calendar store settings rendered: \(url.path)")
    }
}
