import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostNodeTransport
@testable import PlainpostUI
import SwiftUI
import UIKit
import XCTest

/// A calendar that counts what is asked of it. Nothing reaches a network or a real calendar.
final class MobileCalendarFakeService: CalendarServing, @unchecked Sendable {
    private let lock = NSLock()
    private var windowCalls = 0
    var windows: Int { lock.withLock { windowCalls } }

    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google], enabled: true) }
    func connections() async throws -> [NodeCalendarConnection] {
        [.init(id: "c", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true,
               calendars: [.init(id: "work", name: "Work", color: "#557AC6", timezone: "UTC", writable: true, scheduling: true)])]
    }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        lock.withLock { windowCalls += 1 }
        return .init(events: [], window: request.window, coverage: "complete", refreshedAt: "2026-11-01T00:00:00Z", failures: [:], nextCursor: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unsupported }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unsupported }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

/// A server for creates: what `submit` does is up to the test.
final class MobileCalendarCreateService: CalendarServing, @unchecked Sendable {
    private let lock = NSLock()
    private var submitted: [NodeCalendarCommand] = []
    var submitError: Error?
    var receiptsToReturn: (String) -> NodeCalendarReceipt? = { _ in nil }
    var commands: [NodeCalendarCommand] { lock.withLock { submitted } }

    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google], enabled: true) }
    func connections() async throws -> [NodeCalendarConnection] {
        [.init(id: "g", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "me@example.test", delivery: .google, enabled: true,
               calendars: [.init(id: "work", name: "Work", color: "#557AC6", timezone: "UTC", writable: true, scheduling: true, meet: true)]),
         .init(id: "d", generation: 1, kind: .caldav, sendingMailbox: "m", attendeeAddress: "me@home.example", delivery: .email, enabled: true,
               calendars: [.init(id: "home", name: "Home", color: "#488A78", timezone: "UTC", writable: true, scheduling: false)])]
    }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        .init(events: [], window: request.window, coverage: "complete", refreshedAt: "2026-11-01T00:00:00Z", failures: [:], nextCursor: "")
    }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unsupported }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unsupported }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        lock.withLock { submitted.append(command) }
        if let submitError { throw submitError }
        return .init(operationID: command.operationID, owner: .google, calendar: .pending, delivery: .notNeeded, code: "", eventID: "made", revision: "")
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        operationIDs.compactMap { receiptsToReturn($0) }
    }
}

/// Stands in for Apple Calendar: only counts.
final class MobileCalendarEventKitRecorder: AskMailCalendarWriting, @unchecked Sendable {
    private let lock = NSLock()
    private var added = 0
    var events: Int { lock.withLock { added } }
    func addEvent(_ item: AskMailCalendarItem) async throws { lock.withLock { added += 1 } }
    func addReminder(_ item: AskMailReminderItem) async throws {}
}

@MainActor
final class MobileCalendarTests: XCTestCase {
    /// The form validates through the core, as the app does (phase 7 decision 11): a reader core on an empty
    /// directory, kept for the bundle's life, answers the calendar's rules.
    private static let rulesCore: PlainpostCore? = {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mobile-calendar-rules-\(UUID().uuidString)")
        return try? PlainpostCore(configuration: .init(dataDirectory: directory, role: .reader))
    }()

    override class func setUp() {
        super.setUp()
        if let core = rulesCore { CalendarRulesHost.install(CoreCalendarRules(callRaw: { try core.callRaw($0) })) }
    }

    private func draft(title: String = "Budget", calendarID: String = "work") -> CalendarEventDraft {
        let start = Date().addingTimeInterval(3_600)
        return CalendarEventDraft(title: title, start: start, end: start.addingTimeInterval(1_800), timezoneID: "UTC", calendarID: calendarID)
    }

    private func form(_ service: MobileCalendarCreateService, draft: CalendarEventDraft? = nil) async throws -> CalendarEventCreateModel {
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        let connections = try await service.connections()
        let model = try XCTUnwrap(coordinator.begin(draft: draft ?? self.draft(), connections: connections))
        await model.load()
        retained.append(coordinator)
        return model
    }

    private var retained: [CalendarCreateCoordinator] = []

    private func temporaryFiles() throws -> CalendarDeviceFiles {
        let root = FileManager.default.temporaryDirectory.appendingPathComponent("MobileCalendarTests-\(UUID().uuidString)", isDirectory: true)
        addTeardownBlock { try? FileManager.default.removeItem(at: root) }
        return CalendarDeviceFiles(appDataRoot: root)
    }

    func testEventTimeSaysTheDayOnceAndNamesAForeignZoneInWords() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone.current
        // As the producers send a UTC time (an empty zone is a floating wall time, which the core refuses with a Z).
        let start = NodeCalendarTime(kind: .dateTime, value: "2026-11-02T11:00:00Z", timezone: "UTC")
        let end = NodeCalendarTime(kind: .dateTime, value: "2026-11-02T11:30:00Z", timezone: "UTC")
        let here = CalendarEventPopover.timeLabel(start: start, end: end, calendar: calendar)
        XCTAssertEqual(here.components(separatedBy: "November").count, 2, "one date: \(here)")
        XCTAssertFalse(here.contains("GMT"), here)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: TimeZone.current.identifier == "Asia/Tokyo" ? "Europe/Paris" : "Asia/Tokyo"))
        let away = CalendarEventPopover.timeLabel(start: start, end: end, calendar: calendar)
        XCTAssertTrue(away.contains(" Time"), "the zone in words: \(away)")
        XCTAssertFalse(away.contains("GMT"), away)
    }

    func testGuestNamesComeFromTheConversation() {
        let message = MessageSummary(
            id: MessageID("m"), threadID: nil, from: EmailAddress("Maria.Chen@northwind.example"), fromDisplayName: "Maria Chen", subject: "s", preview: "p",
            smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false, body: "b"
        )
        XCTAssertEqual(ConversationEventPrefill.guestNames(messages: [message])["maria.chen@northwind.example"], "Maria Chen")
    }

    func testGuestLimitsMatchTheNode() async throws {
        let model = try await form(MobileCalendarCreateService())
        model.draft.guests = (0..<CalendarEventDraft.maximumGuests).map { "g\($0)@example.test" }
        XCTAssertNil(model.problem, "fifty is allowed, as on the Node")
        model.draft.guests.append("one-more@example.test")
        XCTAssertEqual(model.problem, .tooManyGuests)
        XCTAssertFalse(model.canSave)
        XCTAssertEqual(model.message, "Up to 50 guests.")
        model.draft.guests = ["not an address"]
        XCTAssertEqual(model.problem, .invalidGuest("not an address"))
        XCTAssertEqual(CalendarEventDraft.maximumGuests, 50)
    }

    func testMeetChoiceOnlyOnGoogleCalendars() async throws {
        let model = try await form(MobileCalendarCreateService())
        model.choose(calendarID: "work")
        XCTAssertTrue(model.meetingChoices.contains(.googleMeet))
        model.choose(calendarID: "home")
        XCTAssertFalse(model.meetingChoices.contains(.googleMeet))
    }

    /// The core follows the create after a quit (P7-u1, decision 12); what it owes the app waits on the effects
    /// ledger, and the next launch's sweep records it without sending anything.
    func testBackgroundedCreateIsSettledAfterALaunchAndNeverClaimsNotSaved() async throws {
        let files = try temporaryFiles()
        let service = MobileCalendarCreateService()
        service.submitError = NodeCalendarError.deliveryUncertain
        // A suspended phone loses the reply.
        var first: CalendarCreateCoordinator? = CalendarCreateCoordinator(service: service, stores: .transient, files: files)
        let connections = try await service.connections()
        let model = try XCTUnwrap(first?.begin(draft: draft(), connections: connections))
        await model.load()
        await model.save()
        XCTAssertNotEqual(model.toast?.title, "Event not saved", "the send may have arrived")
        XCTAssertNotNil(model.pendingCreate, "the pending event shows")
        let sent = try XCTUnwrap(service.commands.first?.operationID)
        XCTAssertEqual(files.loadEffects().keys.sorted(), [sent], "owed after the next launch")
        first = nil

        // The next launch reads it, and sends nothing.
        let later = MobileCalendarCreateService()
        later.receiptsToReturn = { .init(operationID: $0, owner: .google, calendar: .confirmed, delivery: .notNeeded, code: "", eventID: "made", revision: "v1") }
        await CalendarCreateEffects(files: files).sweep(later, stores: .transient, now: Date())
        XCTAssertTrue(files.loadEffects().isEmpty, "recorded")
        XCTAssertTrue(later.commands.isEmpty, "never a second event")
    }

    func testTryAgainKeepsTypedForm() async throws {
        let service = MobileCalendarCreateService()
        service.submitError = NodeCalendarError.unavailable
        let model = try await form(service, draft: draft(title: "Typed by hand"))
        model.draft.notes = "Also typed"
        await model.save()
        model.tryAgain()
        XCTAssertTrue(model.isOpen)
        XCTAssertEqual(model.draft.title, "Typed by hand")
        XCTAssertEqual(model.draft.notes, "Also typed")
    }

    func testAskMailAddUsesPlainpostCalendar() async throws {
        let service = MobileCalendarCreateService()
        let eventKit = MobileCalendarEventKitRecorder()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        let writer = RoutingAskMailCalendarWriter(
            plainpost: { PlainpostCalendarAskMailWriter(service: service, coordinator: coordinator) },
            isMember: { true }, eventKit: eventKit
        )
        try await writer.addEvent(AskMailCalendarItem(title: "Flight", start: Date().addingTimeInterval(3_600), end: nil, location: nil, notes: nil))
        XCTAssertEqual(service.commands.first?.create?.title, "Flight")
        XCTAssertEqual(eventKit.events, 0)
    }

    func testAskMailMemberWithoutAuthorityErrors() async throws {
        let eventKit = MobileCalendarEventKitRecorder()
        var prepared = 0
        let writer = RoutingAskMailCalendarWriter(
            plainpost: { nil }, isMember: { true }, eventKit: eventKit, prepare: { prepared += 1 }
        )
        do {
            try await writer.addEvent(AskMailCalendarItem(title: "Flight", start: Date().addingTimeInterval(3_600), end: nil, location: nil, notes: nil))
            XCTFail("a member's event never goes somewhere else")
        } catch AskMailCalendarError.plainpostCalendar {}
        XCTAssertEqual(eventKit.events, 0)
        XCTAssertEqual(prepared, 1, "the iPhone builds its calendar on first need, so it tries first")
    }

    func testAskMailPreparesTheCalendarThenUsesIt() async throws {
        let service = MobileCalendarCreateService()
        let coordinator = CalendarCreateCoordinator(service: service, stores: .transient)
        var ready = false
        let writer = RoutingAskMailCalendarWriter(
            plainpost: { ready ? PlainpostCalendarAskMailWriter(service: service, coordinator: coordinator) : nil },
            isMember: { true }, eventKit: MobileCalendarEventKitRecorder(), prepare: { ready = true }
        )
        try await writer.addEvent(AskMailCalendarItem(title: "Flight", start: Date().addingTimeInterval(3_600), end: nil, location: nil, notes: nil))
        XCTAssertEqual(service.commands.count, 1)
    }

    func testAskMailOffSyncKeepsAppleCalendar() async throws {
        let eventKit = MobileCalendarEventKitRecorder()
        let writer = RoutingAskMailCalendarWriter(plainpost: { nil }, isMember: { false }, eventKit: eventKit)
        try await writer.addEvent(AskMailCalendarItem(title: "Flight", start: Date().addingTimeInterval(3_600), end: nil, location: nil, notes: nil))
        XCTAssertEqual(eventKit.events, 1)
    }

    private final class Shown: ObservableObject {
        @Published var isShown = true
    }

    private struct Host: View {
        @ObservedObject var shown: Shown
        let model: CalendarWeekViewModel
        var body: some View {
            NavigationStack {
                MobileCalendarLoaded(model: model, isShown: shown.isShown, openMessage: { _ in }, openSettings: {})
            }
            // A window made here isn't foregrounded by the scene.
            .environment(\.scenePhase, .active)
        }
    }

    private func wait(_ what: String, until condition: () -> Bool) async {
        let deadline = Date().addingTimeInterval(10)
        while !condition(), Date() < deadline { try? await Task.sleep(for: .milliseconds(50)) }
        XCTAssertTrue(condition(), what)
    }

    func testHiddenTabStopsRefresh() async {
        let service = MobileCalendarFakeService()
        let model = CalendarWeekViewModel(service: service)
        let shown = Shown()
        let scene = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first
        let window = scene.map(UIWindow.init(windowScene:)) ?? UIWindow(frame: UIScreen.main.bounds)
        window.rootViewController = UIHostingController(rootView: Host(shown: shown, model: model))
        window.makeKeyAndVisible()
        defer { window.isHidden = true }

        await wait("reads while shown") { model.isVisible && model.isRefreshingPeriodically }
        shown.isShown = false
        await wait("hiding the tab stops it") { !model.isVisible && !model.isRefreshingPeriodically }
        let reads = service.windows
        try? await Task.sleep(for: .milliseconds(300))
        XCTAssertEqual(service.windows, reads, "nothing is read while hidden")
        shown.isShown = true
        await wait("showing it again starts it") { model.isVisible && service.windows > reads }
    }
}
