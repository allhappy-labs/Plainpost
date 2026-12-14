import XCTest
#if os(macOS)
import AppKit
import SwiftUI
#endif
@testable import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostNodeTransport
import PlainpostServiceIPC
@_spi(DesignPreview) @testable import PlainpostUI

@MainActor
final class CalendarWeekViewModelTests: XCTestCase {
    // Hosted weeks open on the app's default view, whatever an earlier run remembered (CalendarModeTestDefaults).
    override func setUp() async throws { CalendarModeTestDefaults.isolate() }
    override func tearDown() async throws { CalendarModeTestDefaults.restore() }

    private let now = ISO8601DateFormatter().date(from: "2026-09-16T12:00:00Z")!
    func testSelectedWindowAndAdjacentPrefetchNeverReplaceSelection() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        await model.load(refresh: true)
        let selected = try XCTUnwrap(model.snapshot?.window)
        await model.waitForPrefetch()
        XCTAssertEqual(model.snapshot?.window, selected)
        let windows = await service.windows
        XCTAssertEqual(windows.count, 3)
        XCTAssertEqual(Set(windows.map(\.start)).count, 3)
        // Only the visible week asks the Node to refresh; adjacent prefetches read.
        let refreshes = await service.refreshes
        XCTAssertEqual(refreshes, [true, false, false])
        model.stop()
    }
    /// The agenda reads 30 days from the date, in pages: a window can't be longer than 31 days.
    func testAgendaReadsAWindowTheNodeAcceptsAndPagesForward() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        model.range = .agenda
        await model.load(refresh: true)
        await model.loadMoreAgenda()
        await model.loadMoreAgenda()
        let windows = await service.windows
        XCTAssertEqual(windows.count, 3, "no adjacent weeks are read for an agenda")
        let formatter = ISO8601DateFormatter()
        for window in windows {
            let days = try XCTUnwrap(formatter.date(from: window.end)).timeIntervalSince(try XCTUnwrap(formatter.date(from: window.start))) / 86_400
            XCTAssertLessThanOrEqual(days, 31)
        }
        XCTAssertEqual(windows[0].end, windows[1].start, "each page starts where the last ended")
        XCTAssertEqual(windows[1].end, windows[2].start)
        XCTAssertEqual(model.agendaEnd.map(formatter.string), windows[2].end)
        model.stop()
    }

    func testAPhoneFollowsTheDeviceZoneNotTheSavedOne() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let other = TimeZone.current.identifier == "Asia/Tokyo" ? "Europe/Paris" : "Asia/Tokyo"
        try files.saveViewSettings(.init(timezoneID: other, showDeclined: false, visible: [], known: []))
        let service = CalendarWeekService()
        XCTAssertEqual(CalendarWeekViewModel(service: service, clock: { self.now }, files: files).timezoneID, other, "the Mac's picker stays")
        XCTAssertEqual(CalendarWeekViewModel(service: service, clock: { self.now }, files: files, followsDeviceZone: true).timezoneID, TimeZone.current.identifier)
    }

    func testComingBackAfterTheDayEndedShowsToday() async throws {
        let service = CalendarWeekService()
        var today = now
        let model = CalendarWeekViewModel(service: service, clock: { today })
        await model.start()
        model.stop()
        today = now.addingTimeInterval(2 * 86_400)
        await model.start()
        XCTAssertTrue(model.calendar.isDate(model.selectedDate, inSameDayAs: today))
        model.stop()
    }

    func testComingBackLeavesAChosenDayAlone() async throws {
        let service = CalendarWeekService()
        var today = now
        let model = CalendarWeekViewModel(service: service, clock: { today })
        let chosen = now.addingTimeInterval(9 * 86_400)
        model.selectedDate = chosen
        await model.start()
        model.stop()
        today = now.addingTimeInterval(2 * 86_400)
        await model.start()
        XCTAssertEqual(model.selectedDate, chosen)
        model.stop()
    }

    /// Day and Week read the same week: switching between them reads nothing; the agenda reads.
    func testSwitchingDayAndWeekReadsNothing() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        await model.start()
        await model.waitForPrefetch()
        let before = await service.windows.count
        await model.switchMode(.day)
        await model.switchMode(.week)
        let same = await service.windows.count
        XCTAssertEqual(same, before)
        await model.switchMode(.agenda)
        let agenda = await service.windows.count
        XCTAssertGreaterThan(agenda, before, "the agenda's days are read")
        model.stop()
    }

    func testAnotherDayInTheWeekReadsNothing() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        await model.load(refresh: true)
        await model.waitForPrefetch()
        let before = await service.windows.count
        let interval = try XCTUnwrap(model.interval)
        await model.selectDay(interval.start)
        let same = await service.windows.count
        XCTAssertEqual(same, before)
        await model.selectDay(interval.start.addingTimeInterval(-86_400))
        let moved = await service.windows.count
        XCTAssertGreaterThan(moved, before, "the week before is read")
        model.stop()
    }

    #if os(macOS)
    /// Key-window changes of other windows (mail, settings, sheets) never reload
    /// the calendar week.
    func testOnlyTheCalendarWindowBecomingKeyRefreshes() {
        let calendarWindow = NSWindow(), other = NSWindow()
        XCTAssertTrue(CalendarWeekView.refreshesOnKey(calendarWindow, host: calendarWindow))
        XCTAssertFalse(CalendarWeekView.refreshesOnKey(other, host: calendarWindow))
        XCTAssertFalse(CalendarWeekView.refreshesOnKey(other, host: nil))
    }
    #endif
    func testLateWindowCannotReplaceNewSelectionAndStopRejectsLateResult() async throws {
        let service = CalendarWeekService(); await service.holdNextWindow()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        let first = Task { await model.load(refresh: true) }
        await service.waitForHeldWindow()
        await model.moveWeek(by: 1)
        let selected = model.snapshot?.window
        await service.releaseWindow(); await first.value
        XCTAssertEqual(model.snapshot?.window, selected)
        XCTAssertNotNil(selected)
        await service.holdNextWindow()
        let last = Task { await model.load(refresh: true) }
        await service.waitForHeldWindow()
        model.stop(); await service.releaseWindow(); await last.value
        XCTAssertEqual(model.snapshot?.window, selected)
    }
    /// The core keeps the calendar's cache now (decision 12): a failed refresh keeps the week on screen and says so.
    func testFailureKeepsTheWeekOnScreen() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        await model.load(refresh: true); await model.waitForPrefetch()
        await service.fail()
        await model.load(refresh: true)
        XCTAssertNotNil(model.snapshot)
        XCTAssertTrue(model.isCached)
        XCTAssertNotNil(model.errorMessage)
        model.stop()
    }
    func testSettingsAndSnapshotsAreAccountScopedOwnerOnlyAndPurgeable() throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let a = CalendarSnapshotCache(accountID: "../account-a", appDataRoot: root)
        let b = CalendarSnapshotCache(accountID: "account-b", appDataRoot: root)
        let settings = CalendarAccountSettings(timezoneID: "Europe/Zurich", visibleCalendarIDs: ["work"], showDeclined: true)
        try a.saveSettings(settings)
        XCTAssertEqual(try a.loadSettings(), settings)
        XCTAssertNil(try b.loadSettings())
        let attributes = try FileManager.default.attributesOfItem(atPath: a.directory.appendingPathComponent("settings.json").path)
        XCTAssertEqual((attributes[.posixPermissions] as? NSNumber)?.intValue, 0o600)
        XCTAssertTrue(a.directory.path.hasPrefix(root.path))
        let contents = try String(contentsOf: a.directory.appendingPathComponent("settings.json"), encoding: .utf8)
        XCTAssertFalse(contents.lowercased().contains("password"))
        try a.clear(); XCTAssertNil(try a.loadSettings())
    }
    func testCalendarNavigationLeavesIOSArraysAndMailContextIntact() {
        XCTAssertEqual(PlainpostDestination.iOSPrimaryDestinations.map(\.rawValue), ["smartInbox", "allInboxes", "drafts", "sent", "archive", "trash", "approvalQueue", "aiIndexStatus", "settings"])
        #if os(macOS)
        XCTAssertTrue(PlainpostDestination.primaryDestinations.contains(.calendar))
        XCTAssertEqual(PlainpostRootWorkspacePresentation.resolve(for: .calendar), .sidebarAndWorkspace)
        #endif
        let context = MailboxListContext.mailbox(destination: .allInboxes)
        var navigation = MailboxWorkspaceNavigationState(initialContext: context)
        navigation.openReader(messageID: "message", from: context)
        let before = navigation
        #if os(macOS)
        XCTAssertTrue(navigation.leave(for: .calendar))
        #endif
        XCTAssertEqual(navigation, before)
    }
}

actor CalendarWeekService: CalendarServing {
    var windows: [NodeCalendarWindow] = []
    var refreshes: [Bool] = []
    var calendarIDs = ["work"]
    func setCalendarIDs(_ ids: [String]) { calendarIDs = ids }
    var shouldFail = false
    var coverage = "complete"
    func partial() { coverage = "partial" }
    var lastCommand: NodeCalendarConnectionCommand?
    private var hold = false
    private var held: CheckedContinuation<Void, Never>?
    private var observer: CheckedContinuation<Void, Never>?
    func fail() { shouldFail = true }
    func holdNextWindow() { hold = true }
    func waitForHeldWindow() async { if held == nil { await withCheckedContinuation { observer = $0 } } }
    func releaseWindow() { held?.resume(); held = nil }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google, .caldav], enabled: true, google: .init(clientID: "client")) }
    func connections() async throws -> [NodeCalendarConnection] { guard !calendarIDs.isEmpty else { return [] }; return [.init(id: "caldav", generation: 1, kind: .caldav, sendingMailbox: "mail", attendeeAddress: "me@example.test", delivery: .email, enabled: true, calendars: calendarIDs.map { .init(id: $0, name: $0 == "work" ? "Work" : $0, color: "#4A78DF", timezone: "Europe/Zurich", writable: true, scheduling: false) })] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        windows.append(request.window); refreshes.append(request.refresh)
        if hold { hold = false; await withCheckedContinuation { held = $0; observer?.resume(); observer = nil } }
        if shouldFail { throw NodeCalendarError.unavailable }
        return .init(events: [], window: request.window, coverage: coverage, refreshedAt: request.window.start, failures: ["caldav": "Reconnect required"], nextCursor: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { lastCommand = command; throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}


extension CalendarWeekViewModelTests {
    func testCalDAVRequiresExplicitMailboxAndAttendeeAndClearsPassword() async throws {
        let service = CalendarWeekService()
        let settings = CalendarSettingsModel(service: service)
        settings.endpoint = "https://purelymail.com"
        settings.username = "calendar-login"
        settings.password = "private-password"
        XCTAssertFalse(settings.canConnectCalDAV)
        settings.sendingMailboxID = "mailbox-123"
        XCTAssertFalse(settings.canConnectCalDAV)
        settings.attendeeAddress = "me@example.test"
        XCTAssertTrue(settings.canConnectCalDAV)
        await settings.connectCalDAV()
        XCTAssertEqual(settings.password, "")
        XCTAssertNotNil(settings.errorMessage)
        XCTAssertTrue(settings.connections.isEmpty)
    }
    func testCalendarEventAccessibilityIncludesDateTimeCalendarAndStatus() async throws {
        let model = CalendarDesignPreview.model(scenario: "overlap")
        await model.load(refresh: true)
        let event = try XCTUnwrap(model.events.first)
        let label = CalendarEventPopover.accessibilityLabel(event: event, calendarName: "Work", calendar: model.calendar)
        XCTAssertTrue(label.contains(event.title))
        XCTAssertTrue(label.contains("Work"))
        XCTAssertTrue(label.contains("September"))
        XCTAssertTrue(label.contains("Accepted") || label.contains("Needs response"))
        XCTAssertEqual(Set(model.placements.filter { $0.allDaySpan == 0 }.map(\.columnCount)), [3])
        model.stop()
    }
}


extension CalendarWeekViewModelTests {
    /// P7-u2 (decision 1): a Direct device builds its calendar too (each Direct account's own); only the factory's
    /// "no account with a calendar" leaves none.
    func testADirectDeviceBuildsItsOwnCalendar() async throws {
        let built = CalendarFactoryCounter()
        let model = DeviceAccountModel(calendarAuthorityFactory: {
            built.count += 1
            return TestAccountCalendar(CalendarSessionTestService(), accountID: "account-a")
        })
        await model.prepareCalendarAuthority()
        XCTAssertNotNil(model.calendarAuthority)
        XCTAssertEqual(built.count, 1)

        let none = DeviceAccountModel(calendarAuthorityFactory: { throw AccountRuntimeError.secretUnavailable })
        await none.prepareCalendarAuthority()
        XCTAssertNil(none.calendarAuthority, "no account with a calendar, no calendar")
    }

    func testTheCalendarFollowsTheNodeAccountMembership() async throws {
        let authority = TestAccountCalendar(CalendarSessionTestService(), accountID: "account-a")
        let runner = CalendarMembershipRunner(state: PlainpostNodeAccountState(membership: .member, hasSession: true))
        let page = NodeAccountPageModel(dependencies: .init(
            performer: runner, authenticator: NoopLocalApprovalAuthenticator(), deviceLabel: "Mac",
            profileStore: SyncNodeBootstrapProfileStore(secretStore: InMemoryAccountSecretStore(), accessGroup: nil)
        ))
        // The core's accounts with a calendar: the Node's while a member; none once the device left (P7-u2: a Direct
        // account would bring its own).
        let accounts = CalendarAccountsState()
        let model = DeviceAccountModel(nodeAccountPage: page, isNodeAccount: true, calendarAuthorityFactory: {
            guard accounts.hasAny else { throw AccountRuntimeError.secretUnavailable }
            return authority
        })
        await model.prepareCalendarAuthority()
        XCTAssertNotNil(model.calendarAuthority)

        accounts.hasAny = false
        runner.state = PlainpostNodeAccountState(membership: .removed)
        await page.refresh()
        XCTAssertFalse(model.isNodeAccount)
        let goneBy = ContinuousClock.now + .seconds(20)
        while model.calendarAuthority != nil, ContinuousClock.now < goneBy { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertNil(model.calendarAuthority, "a removed device has no Node calendar")
        do { _ = try await authority.capabilities(); XCTFail("the dropped authority remained active") } catch { XCTAssertTrue(error is CancellationError) }
    }

    /// A route change (joining or leaving the Node) while a build is under way drops that build, built over the old
    /// routes: the calendar is built again over the new ones, not left missing until something else asks.
    func testAMembershipChangeDuringABuildBuildsAgain() async throws {
        let gate = CalendarFactoryGate()
        let built = CalendarFactoryCounter()
        let model = DeviceAccountModel(isNodeAccount: true, calendarAuthorityFactory: {
            built.count += 1
            if built.count == 1 { await gate.wait() }
            return TestAccountCalendar(CalendarSessionTestService(), accountID: "account-\(built.count)")
        })
        let first = Task { await model.prepareCalendarAuthority() }
        while built.count == 0 { await Task.yield() }
        model.membershipChanged(to: false)
        for _ in 0..<50 { await Task.yield() }
        await gate.open()
        await first.value
        let builtBy = ContinuousClock.now + .seconds(20)
        while model.calendarAuthority == nil, ContinuousClock.now < builtBy { try? await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(model.calendarAuthority?.accountID, "account-2", "built again over the routes after the change")
        XCTAssertEqual(built.count, 2)
    }
}
private actor CalendarFactoryGate {
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []
    func wait() async {
        if isOpen { return }
        await withCheckedContinuation { waiters.append($0) }
    }
    func open() {
        isOpen = true
        waiters.forEach { $0.resume() }
        waiters = []
    }
}
@MainActor
private final class CalendarFactoryCounter { var count = 0 }
private final class CalendarAccountsState: @unchecked Sendable {
    private let lock = NSLock()
    private var any = true
    var hasAny: Bool {
        get { lock.withLock { any } }
        set { lock.withLock { any = newValue } }
    }
}
private final class CalendarMembershipRunner: PlainpostNodeTrustPerforming, @unchecked Sendable {
    var state: PlainpostNodeAccountState
    init(state: PlainpostNodeAccountState) { self.state = state }
    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        PlainpostNodeTrustReply(state: state)
    }
}
private struct CalendarSessionTestService: CalendarServing {
    func capabilities() async throws -> NodeCalendarCapabilities { throw NodeCalendarError.unavailable }
    func connections() async throws -> [NodeCalendarConnection] { throw NodeCalendarError.unavailable }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { throw NodeCalendarError.unavailable }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { throw NodeCalendarError.unavailable }
}


extension CalendarWeekViewModelTests {
    func testStoppingDuringInitialLoadDoesNotRestartPeriodicWork() async {
        let service = CalendarWeekService(); await service.holdNextWindow()
        let model = CalendarWeekViewModel(service: service)
        let opening = Task { await model.start() }
        await service.waitForHeldWindow()
        model.stop(); await service.releaseWindow(); await opening.value
        XCTAssertFalse(model.isVisible)
        XCTAssertFalse(model.isRefreshingPeriodically)
    }
    func testInitialCalendarVisibilitySurvivesOfflineRelaunch() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: files)
        await model.load(refresh: true); model.stop()
        let restored = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: files)
        XCTAssertEqual(restored.visibleCalendarIDs, ["work"])
    }
    func testReconnectUsesConnectionGenerationAndExplicitMapping() async throws {
        let service = CalendarWeekService()
        let model = CalendarSettingsModel(service: service)
        let connection = NodeCalendarConnection(id: "existing", generation: 7, kind: .caldav, sendingMailbox: "chosen-mailbox", attendeeAddress: "chosen@example.test", delivery: .email, enabled: false)
        model.beginReconnect(connection)
        XCTAssertEqual(model.endpoint, "")
        model.endpoint = "https://dav.example.test"
        model.username = "dav"; model.password = "private"
        await model.connectCalDAV()
        let capturedCommand = await service.lastCommand
        let command = try XCTUnwrap(capturedCommand)
        XCTAssertEqual(command.connectionID, "existing")
        XCTAssertEqual(command.expectedGeneration, 7)
        XCTAssertEqual(command.sendingMailboxID, "chosen-mailbox")
        XCTAssertEqual(command.attendeeAddress, "chosen@example.test")
        XCTAssertEqual(model.password, "")
    }
}


#if os(macOS)
extension CalendarWeekViewModelTests {
    func testHostedWeekExposesNamedControlsAndActionableEvents() async throws {
        for scenario in ["normal", "all-day"] {
            let model = CalendarDesignPreview.model(scenario: scenario)
            if scenario == "all-day" { model.timezoneID = "America/Los_Angeles" }
            await model.load(refresh: true)
            NSApplication.shared.accessibilitySetValue(true, forAttribute: NSAccessibility.Attribute(rawValue: "AXEnhancedUserInterface"))
            let host = NSHostingView(rootView: CalendarWeekView(model: model))
            let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 1200, height: 760), styleMask: [.titled], backing: .buffered, defer: false)
            window.contentView = host; window.makeKeyAndOrderFront(nil)
            defer { model.stop(); window.orderOut(nil) }
            host.frame = NSRect(x: 0, y: 0, width: 1200, height: 760)
            host.layoutSubtreeIfNeeded()
            for _ in 0..<10 { try await Task.sleep(for: .milliseconds(20)) }
            // SwiftUI virtual elements implement the informal NSObject AX API,
            // while native controls implement NSAccessibilityProtocol.
            func attribute(_ object: NSObject, _ name: NSAccessibility.Attribute) -> Any? {
                if let element = object as? any NSAccessibilityProtocol {
                    switch name {
                    case .children: return element.accessibilityChildren()
                    case .identifier: return element.accessibilityIdentifier()
                    case .description: return element.accessibilityLabel()
                    case .role: return element.accessibilityRole()?.rawValue
                    default: break
                    }
                }
                let selectorName: String
                switch name { case .children: selectorName = "accessibilityChildren"; case .identifier: selectorName = "accessibilityIdentifier"; case .description: selectorName = "accessibilityLabel"; case .role: selectorName = "accessibilityRole"; default: return nil }
                let selector = NSSelectorFromString(selectorName)
                if object.responds(to: selector) { return object.perform(selector)?.takeUnretainedValue() }
                return object.accessibilityAttributeValue(name)
            }
            func elements(_ value: Any, depth: Int = 0) -> [NSObject] {
                guard depth < 30, let element = value as? NSObject else { return [] }
                return [element] + ((attribute(element, .children) as? [Any]) ?? []).flatMap { elements($0, depth: depth + 1) }
            }
            let tree = elements(window)
            let labels = tree.compactMap { attribute($0, .description) as? String }
            XCTAssertTrue(labels.contains(where: { $0.contains("Previous week") }))
            let event = try XCTUnwrap(tree.first { attribute($0, .identifier) as? String == "calendar.event.\(scenario == "normal" ? "standup" : "trip")" })
            XCTAssertEqual(attribute(event, .role) as? String, "AXButton")
            XCTAssertTrue((attribute(event, .description) as? String)?.contains("Work") == true)
            if let control = event as? any NSAccessibilityProtocol { XCTAssertTrue(control.accessibilityPerformPress()) }
            else {
                let selector = NSSelectorFromString("accessibilityPerformPress")
                XCTAssertTrue(event.responds(to: selector))
                typealias Press = @convention(c) (NSObject, Selector) -> Bool
                let press = unsafeBitCast(event.method(for: selector), to: Press.self)
                XCTAssertTrue(press(event, selector))
            }
            XCTAssertEqual(model.selectedEventID, scenario == "normal" ? "standup" : "trip")
            let accessibleLabel = try XCTUnwrap(attribute(event, .description) as? String)
            if scenario == "all-day" {
                XCTAssertTrue(accessibleLabel.contains("Monday, September 14 – Wednesday, September 16"), accessibleLabel)
            }
            print("Calendar hosted AX \(scenario): \(accessibleLabel)")
        }
    }
}
#endif


extension CalendarWeekViewModelTests {
    func testCalDAVOffersOnlyAuthenticatedSendingMailboxChoices() async {
        let authority = TestAccountCalendar(CalendarSessionTestService(), accountID: "account", sendingMailboxes: [.init(id: "selected", name: "Drafts · me@example.test")])
        let model = CalendarSettingsModel(service: authority)
        // The calendar's list is read with the rest (P7-u1: the core's calendar reads it each time).
        await model.load()
        XCTAssertEqual(model.sendingMailboxes.map(\.id), ["selected"])
        // The only mailbox is chosen: there is nothing to pick.
        XCTAssertEqual(model.sendingMailboxID, "selected")
        model.endpoint = "https://dav.example.test"; model.username = "dav"; model.password = "secret"; model.attendeeAddress = "me@example.test"
        model.sendingMailboxID = "unknown"
        XCTAssertFalse(model.canConnectCalDAV)
        model.sendingMailboxID = "selected"
        XCTAssertTrue(model.canConnectCalDAV)
    }

    /// `CalendarSendingMailbox.name` is a Node display label (e.g. "Drafts"), not
    /// necessarily an email, so "Sends as" must use the attendee address the
    /// user entered, never a lookup into the listed mailbox names.
    func testSendsAsLabelUsesAttendeeAddressNotMailboxDisplayName() {
        let connection = NodeCalendarConnection(id: "existing", generation: 1, kind: .caldav, sendingMailbox: "selected", attendeeAddress: "me@example.test", delivery: .email, enabled: true)
        XCTAssertEqual(CalendarSettingsModel.sendsAsLabel(connection), "Sends as me@example.test")
    }

    /// The empty-mailbox state must be able to reach a connectable state: Retry
    /// re-reads the sending-mailbox list, rather than being a dead end.
    func testRetryMailboxDiscoveryReachesConnectableState() async {
        let authority = TestAccountCalendar(CalendarSessionTestService(), accountID: "account", sendingMailboxes: [])
        let model = CalendarSettingsModel(service: authority, refreshSendingMailboxes: { [.init(id: "discovered", name: "Drafts")] })
        XCTAssertTrue(model.sendingMailboxes.isEmpty)
        await model.retryMailboxDiscovery()
        XCTAssertEqual(model.sendingMailboxes.map(\.id), ["discovered"])
        model.endpoint = "https://dav.example.test"; model.username = "dav"; model.password = "secret"
        model.sendingMailboxID = "discovered"; model.attendeeAddress = "me@example.test"
        XCTAssertTrue(model.canConnectCalDAV)
    }

    /// With no refresh path wired (design previews, or a non-session authority
    /// override), Retry still falls back to a plain reload instead of throwing.
    func testRetryMailboxDiscoveryWithoutRefreshPathFallsBackToLoad() async {
        let authority = TestAccountCalendar(CalendarSessionTestService(), accountID: "account", sendingMailboxes: [])
        let model = CalendarSettingsModel(service: authority)
        await model.retryMailboxDiscovery()
        XCTAssertTrue(model.sendingMailboxes.isEmpty)
    }

    /// Retry must be gated like every sibling control: a second call while the
    /// first is still in flight is a no-op, not a second concurrent fetch.
    func testRetryMailboxDiscoveryIgnoresSecondCallWhileFirstIsInFlight() async {
        let authority = TestAccountCalendar(CalendarSessionTestService(), accountID: "account", sendingMailboxes: [])
        let gate = RetryMailboxGate()
        let fetchCount = RetryMailboxFetchCount()
        let model = CalendarSettingsModel(service: authority, refreshSendingMailboxes: {
            await fetchCount.increment()
            await gate.wait()
            return [.init(id: "discovered", name: "Drafts")]
        })
        let first = Task { await model.retryMailboxDiscovery() }
        while !model.isBusy { await Task.yield() }
        await model.retryMailboxDiscovery()
        let countWhileBusy = await fetchCount.value
        XCTAssertEqual(countWhileBusy, 1, "a retry while busy must not start a second fetch")
        await gate.release()
        await first.value
        let countAfterCompletion = await fetchCount.value
        XCTAssertFalse(model.isBusy)
        XCTAssertEqual(countAfterCompletion, 1)
        XCTAssertEqual(model.sendingMailboxes.map(\.id), ["discovered"])
    }
}

private actor RetryMailboxGate {
    private var continuation: CheckedContinuation<Void, Never>?
    func wait() async { await withCheckedContinuation { continuation = $0 } }
    func release() { continuation?.resume(); continuation = nil }
}
private actor RetryMailboxFetchCount {
    private(set) var value = 0
    func increment() { value += 1 }
}


extension CalendarWeekViewModelTests {
    func testPartialFailureCannotEraseShownEvents() async throws {
        let service = CalendarWeekService()
        let model = CalendarWeekViewModel(service: service, clock: { self.now })
        await model.load(refresh: true)
        let shown = Set(model.snapshot?.events.map(\.id) ?? [])
        await service.partial()
        await model.load(refresh: true)
        XCTAssertTrue(shown.isSubset(of: Set(model.snapshot?.events.map(\.id) ?? [])))
        XCTAssertTrue(model.isCached)
        model.stop()
    }
}


extension CalendarWeekViewModelTests {
    func testReturningFromCalendarPreservesTheSmartInboxReader() {
        var navigation = MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .smartInbox))
        navigation.openReader(messageID: "message", from: .mailbox(destination: .smartInbox))
        XCTAssertEqual(navigation.calendarReturnContext(destination: .smartInbox), .mailbox(destination: .smartInbox))
        XCTAssertNil(navigation.calendarReturnContext(destination: .allInboxes))
    }
}



extension CalendarWeekViewModelTests {
    /// The week's filters are the device's view settings, keyed by (account, calendar) (decision 4).
    func testDeclinedAndCalendarFiltersPersist() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let files = CalendarDeviceFiles(appDataRoot: root)
        let model = CalendarWeekViewModel(service: CalendarWeekService(), clock: { self.now }, files: files)
        await model.load(refresh: true)
        XCTAssertEqual(files.loadViewSettings()?.visible.map(\.calendarID), ["work"])
        model.showDeclined = true
        model.visibleCalendarIDs = []
        XCTAssertTrue(model.events.isEmpty)
        XCTAssertEqual(files.loadViewSettings()?.visible, [])
        XCTAssertEqual(files.loadViewSettings()?.showDeclined, true)
        XCTAssertEqual(files.loadViewSettings()?.known.map(\.calendarID), ["work"])
        model.stop()
    }
}


extension CalendarWeekViewModelTests {
    func testFirstSetupReturnAndRelaunchIncludeNewCalendars() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        for relaunch in [false, true] {
            let cache = CalendarDeviceFiles(appDataRoot: root.appendingPathComponent("first-setup-\(relaunch)"))
            let service = CalendarWeekService()
            await service.setCalendarIDs([])
            var model = CalendarWeekViewModel(service: service, clock: { self.now }, files: cache)
            await model.load(refresh: true); await model.waitForPrefetch()
            XCTAssertTrue(model.visibleCalendarIDs.isEmpty)
            if relaunch { model.stop(); model = CalendarWeekViewModel(service: service, clock: { self.now }, files: cache) }
            await service.setCalendarIDs(["work"])
            await model.load(refresh: true)
            XCTAssertEqual(model.visibleCalendarIDs, ["work"], "first setup after relaunch=\(relaunch)")
            model.stop()
        }
    }

    func testNewCalendarIsIncludedWithoutRestoringDeliberateExclusions() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let cache = CalendarDeviceFiles(appDataRoot: root)
        let service = CalendarWeekService()
        let first = CalendarWeekViewModel(service: service, clock: { self.now }, files: cache)
        await first.load(refresh: true); await first.waitForPrefetch()
        first.visibleCalendarIDs = []
        await service.setCalendarIDs([])
        await first.load(refresh: true); await first.waitForPrefetch(); first.stop()
        let relaunched = CalendarWeekViewModel(service: service, clock: { self.now }, files: cache)
        await service.setCalendarIDs(["work", "new"])
        await relaunched.load(refresh: true)
        XCTAssertEqual(relaunched.visibleCalendarIDs, ["new"])
        relaunched.stop()
    }

    func testKnownCalendarsStayExcludedAndANewOneShows() async throws {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let cache = CalendarDeviceFiles(appDataRoot: root)
        let service = CalendarWeekService()
        let known = Set(try await service.connections().flatMap(\.calendars).map { CalendarKey(accountID: "", calendarID: $0.id) })
        try cache.saveViewSettings(.init(timezoneID: "Europe/Zurich", showDeclined: false, visible: [], known: known))
        let model = CalendarWeekViewModel(service: service, clock: { self.now }, files: cache)
        await service.setCalendarIDs(["work", "new"])
        await model.load(refresh: true)
        XCTAssertEqual(model.visibleCalendarIDs, ["new"])
        model.stop()
    }
}


extension CalendarWeekViewModelTests {
    func testReconnectBlocksOppositeProviderAndCancelRestoresNewSetup() async throws {
        for kind in [NodeCalendarProviderKind.google, .caldav] {
            let service = CalendarWeekService()
            let model = CalendarSettingsModel(service: service)
            let connection = NodeCalendarConnection(id: "existing", generation: 7, kind: kind, sendingMailbox: "mail", attendeeAddress: "me@example.test", delivery: kind == .google ? .google : .email, enabled: false)
            await model.load()
            model.beginReconnect(connection)
            model.endpoint = "https://calendar.example.test"; model.username = "user"; model.password = "secret"
            XCTAssertEqual(model.canConnectGoogle, kind == .google)
            XCTAssertEqual(model.canConnectCalDAV, kind == .caldav)
            if kind == .google {
                await model.connectCalDAV()
                let command = await service.lastCommand
                XCTAssertNil(command, "CalDAV cannot target a Google connection")
            }
            model.cancelReconnect()
            XCTAssertNil(model.reconnectingConnection)
            XCTAssertEqual(model.password, "")
            model.password = "new-password"
            model.sendingMailboxID = "mail"; model.attendeeAddress = "me@example.test"
            XCTAssertTrue(model.canConnectGoogle)
            XCTAssertTrue(model.canConnectCalDAV)
            await model.connectCalDAV()
            let captured = await service.lastCommand
            let command = try XCTUnwrap(captured)
            XCTAssertNil(command.connectionID)
            XCTAssertEqual(command.expectedGeneration, 0)
        }
    }
}


extension CalendarWeekViewModelTests {
    func testAllDayPopoverAndAccessibilityPreserveCivilDatesAcrossTimezones() async throws {
        let fixture = CalendarDesignPreview.model(scenario: "all-day")
        await fixture.load(refresh: true)
        var event = try XCTUnwrap(fixture.events.first)
        fixture.stop()
        for (provider, display) in [("Pacific/Auckland", "America/Los_Angeles"), ("America/Los_Angeles", "Pacific/Auckland")] {
            event.start = .init(kind: .date, value: "2026-09-16", timezone: provider)
            event.end = .init(kind: .date, value: "2026-09-17", timezone: provider)
            var calendar = Calendar(identifier: .gregorian)
            calendar.timeZone = try XCTUnwrap(TimeZone(identifier: display))
            let expected = "All day · Wednesday, September 16"
            XCTAssertEqual(CalendarEventPopover.timeLabel(event: event, calendar: calendar), expected)
            let accessible = CalendarEventPopover.accessibilityLabel(event: event, calendarName: "Work", calendar: calendar)
            XCTAssertTrue(accessible.contains(expected), accessible)
            XCTAssertFalse(accessible.contains("September 15"), accessible)
        }
    }

    func testTimedPopoverAndAccessibilityStillConvertTheInstant() async throws {
        let fixture = CalendarDesignPreview.model(scenario: "normal")
        await fixture.load(refresh: true)
        var event = try XCTUnwrap(fixture.events.first)
        fixture.stop()
        event.start = .init(kind: .dateTime, value: "2026-09-16T09:00:00+12:00", timezone: "Pacific/Auckland")
        event.end = .init(kind: .dateTime, value: "2026-09-16T10:00:00+12:00", timezone: "Pacific/Auckland")
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "America/Los_Angeles"))
        let label = CalendarEventPopover.timeLabel(event: event, calendar: calendar)
        XCTAssertTrue(label.contains("Tuesday, September 15, 14:00"), label)
        XCTAssertTrue(label.hasSuffix("14:00 – 15:00 · Pacific Time"), "the day once, the zone in words: \(label)")
        XCTAssertTrue(CalendarEventPopover.accessibilityLabel(event: event, calendarName: "Work", calendar: calendar).contains(label))
    }

    /// A refused end (a wall time a DST gap skips) doesn't hide the start the core still reads.
    func testPopoverShowsTheStartWhenOnlyTheEndIsRefused() async throws {
        let fixture = CalendarDesignPreview.model(scenario: "normal")
        await fixture.load(refresh: true)
        var event = try XCTUnwrap(fixture.events.first)
        fixture.stop()
        event.start = .init(kind: .dateTime, value: "2026-03-08T01:00:00", timezone: "America/Los_Angeles")
        event.end = .init(kind: .dateTime, value: "2026-03-08T02:30:00", timezone: "America/Los_Angeles")
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "America/Los_Angeles"))
        let label = CalendarEventPopover.timeLabel(event: event, calendar: calendar)
        XCTAssertTrue(label.hasPrefix("Sunday, March 8, 01:00 – "), label)
        XCTAssertTrue(label.contains("2026-03-08T02:30:00"), "the refused end as sent: \(label)")
    }
}

extension CalendarWeekViewModelTests {
    func testFailedSetupRowIsNeverShownAsConnected() {
        var connection = NodeCalendarConnection(id: "10000000-0000-4000-8000-000000000001", generation: 1, kind: .caldav, sendingMailbox: "box", attendeeAddress: "me@example.test", delivery: .email, enabled: false)
        XCTAssertEqual(CalendarSettingsModel.connectionStatus(connection), "Setup didn’t finish — connect again to retry")
        connection.enabled = true
        XCTAssertEqual(CalendarSettingsModel.connectionStatus(connection), "Connected")
    }
    func testSetupMessageShowsCalendarLimitFailure() {
        let connection = NodeCalendarConnection(id: "10000000-0000-4000-8000-000000000001", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "", delivery: .google, enabled: true)
        XCTAssertEqual(CalendarSettingsModel.setupMessage(.init(connection: connection, operationID: "op", state: .failed, code: .calendarLimit)), "This account has more than 200 calendars, more than Plainpost can show. Remove or unsubscribe from some, then connect again.")
        XCTAssertEqual(CalendarSettingsModel.setupMessage(.init(connection: connection, operationID: "op", state: .failed, code: .calendarMetadataLimit)), "This account’s calendar names and details are too long to save. Shorten some calendar names, then connect again.")
        XCTAssertEqual(CalendarSettingsModel.setupMessage(.init(connection: connection, operationID: "op", state: .confirmed)), "Calendar connected.")
        XCTAssertEqual(CalendarSettingsModel.setupMessage(.init(connection: connection, operationID: "op", state: .uncertain)), "Finishing setup… Refresh to check.")
    }
}

private actor CapabilityService: CalendarServing {
    let result: Result<Bool, NodeCalendarError>
    init(_ result: Result<Bool, NodeCalendarError>) { self.result = result }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.caldav], enabled: try result.get()) }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { .init(events: [], window: request.window, coverage: "complete", refreshedAt: request.window.start, failures: [:], nextCursor: "") }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

extension CalendarWeekViewModelTests {
    /// Calendar UI follows the capability probe: an enabled Node shows it, a
    /// Node without calendar assembled shows none (settings explain neutrally),
    /// and only a Node without calendar routes asks for an update.
    func testCalendarUIFollowsCapabilityProbe() async throws {
        let enabled = await CalendarAvailability.probe(CapabilityService(.success(true)), lastKnownEnabled: nil)
        let disabled = await CalendarAvailability.probe(CapabilityService(.success(false)), lastKnownEnabled: true)
        let outdated = await CalendarAvailability.probe(CapabilityService(.failure(.unsupported)), lastKnownEnabled: true)
        let offlineKnown = await CalendarAvailability.probe(CapabilityService(.failure(.unavailable)), lastKnownEnabled: true)
        let offlineNew = await CalendarAvailability.probe(CapabilityService(.failure(.unavailable)), lastKnownEnabled: nil)
        XCTAssertEqual([enabled, disabled, outdated, offlineKnown, offlineNew], [.enabled, .disabled, .updateRequired, .enabled, .unknown])
        XCTAssertEqual([enabled, disabled, outdated, offlineKnown, offlineNew].map(\.showsCalendar), [true, false, false, true, false])
        XCTAssertEqual(disabled.settingsMessage, "Calendar isn’t available on your server.")
        XCTAssertFalse(disabled.settingsMessage?.contains("Update") ?? true)
        XCTAssertTrue(outdated.settingsMessage?.contains("Update your server") ?? false)
        // The week view of a disabled Node never tells the user to update it.
        let model = CalendarWeekViewModel(service: CapabilityService(.success(false)), clock: { self.now })
        await model.load(refresh: true)
        XCTAssertEqual(model.errorMessage, "Calendar isn’t available on your server.")
        model.stop()
        let root = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: root) }
        let cache = CalendarSnapshotCache(accountID: "account-a", appDataRoot: root)
        XCTAssertNil(cache.loadAvailability())
        cache.saveAvailability(true)
        XCTAssertEqual(cache.loadAvailability(), true)
    }
    func testSettingsExplainsDisabledNodeWithoutOfferingSetup() async {
        let model = CalendarSettingsModel(service: CapabilityService(.success(false)))
        await model.load()
        XCTAssertEqual(model.availability, .disabled)
        XCTAssertFalse(model.canConnectGoogle)
        model.endpoint = "https://dav.example.test"; model.username = "me"; model.password = "pw"; model.sendingMailboxID = "mail"; model.attendeeAddress = "me@example.test"
        XCTAssertFalse(model.canConnectCalDAV)
        XCTAssertNil(model.errorMessage)
    }
}
