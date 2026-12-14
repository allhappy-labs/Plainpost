import XCTest
@testable import PlainpostAccountRuntime
import PlainpostCalendarPresentation
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

/// A scripted core behind the real merged calendar (P7-u3): the mail sources decide each account's route, each
/// account has its own connections and invitations, and every request is logged.
final class DirectCalendarCore: @unchecked Sendable {
    private let lock = NSLock()
    private var sourceRows: [(id: String, source: String)]
    private var accountConnections: [String: [CoreAPIV1.CalendarWireConnection]] = [:]
    private var accountInvitations: [String: [CoreAPIV1.CalendarWireInvitation]] = [:]
    private var pendingIngest: [String: [String]] = [:]
    private var refuseIngest = false
    private var nodeEnabled = true
    private var connectionsFail = false
    private var log: [CoreAPIV1.Request] = []

    init(_ sources: [(id: String, source: String)]) { sourceRows = sources }

    var requests: [CoreAPIV1.Request] { lock.withLock { log } }
    func setConnections(_ connections: [CoreAPIV1.CalendarWireConnection], for account: String) { lock.withLock { accountConnections[account] = connections } }
    func setInvitations(_ invitations: [CoreAPIV1.CalendarWireInvitation], for account: String) { lock.withLock { accountInvitations[account] = invitations } }
    func setPendingIngest(_ ids: [String], for account: String) { lock.withLock { pendingIngest[account] = ids } }
    func setRefuseIngest(_ refuse: Bool) { lock.withLock { refuseIngest = refuse } }
    func setNodeEnabled(_ enabled: Bool) { lock.withLock { nodeEnabled = enabled } }
    func setConnectionsFail(_ fail: Bool) { lock.withLock { connectionsFail = fail } }

    var service: CoreCalendarService {
        CoreCalendarService(transport: .init(call: { self.answer($0) }, submit: { self.answer($0) }))
    }

    private func route(_ account: String) -> CoreAPIV1.CalendarRoute {
        sourceRows.first { $0.id == account }?.source == "node_backed" ? .node : .direct
    }

    func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
        lock.withLock {
            log.append(request)
            switch request {
            case .mailSources:
                return .init(ok: true, result: .mailSourcesResult(.init(sources: sourceRows.map {
                    .init(accountID: $0.id, source: $0.source, mode: $0.source == "node_backed" ? "node" : nil, generation: 1)
                })))
            case .calendarCapabilities(let read):
                let node = read.accountID.map { route($0) == .node } ?? true
                return .init(ok: true, result: .calendarCapabilitiesResult(.init(
                    enabled: node ? nodeEnabled : true, version: 1, providers: [.caldav], google: .init(configured: false))))
            case .calendarConnections(let read):
                if connectionsFail { return .init(ok: false, error: .init(code: .hostFailed, message: "offline")) }
                return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                    .init(accountID: $0, route: route($0), connections: accountConnections[$0] ?? [])
                })))
            case .calendarCommand(let command):
                return .init(ok: true, result: .calendarCommandResult(.init(receipt: .init(
                    operationID: command.command.operationID, owner: .caldavServer, calendar: .pending, delivery: .notNeeded,
                    code: "", eventID: "event-1", revision: ""))))
            case .calendarInvitations(let read):
                let pending = pendingIngest[read.accountID] ?? []
                return .init(ok: true, result: .calendarInvitationsResult(.init(
                    invitations: (accountInvitations[read.accountID] ?? []).filter { read.messageIDs.contains($0.messageID) },
                    ingestPending: pending.isEmpty ? nil : pending.filter(read.messageIDs.contains))))
            case .calendarIngest:
                if refuseIngest { return .init(ok: false, error: .init(code: .hostFailed, message: "offline")) }
                return .init(ok: true, result: .accepted(.init()))
            case .calendarReceipts:
                return .init(ok: true, result: .calendarReceiptsResult(.init(receipts: [], unknownOperationIDs: [], abandonedOperationIDs: [])))
            default:
                return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
            }
        }
    }

    static func connection(id: String, calendar: String, name: String = "Work", writable: Bool = true) -> CoreAPIV1.CalendarWireConnection {
        .init(id: id, generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "me@example.com", delivery: .email, enabled: true,
              calendars: [.init(id: calendar, name: name, color: "#3366ff", timezone: "UTC", writable: writable, scheduling: false, meet: false)])
    }

    static func invitation(_ id: String, message: String) -> CoreAPIV1.CalendarWireInvitation {
        .init(id: id, eventID: "ev-" + id, messageID: message, uid: "uid-" + id, organizer: "boss@example.com",
              attendeeAddress: "me@example.com", recurrenceID: "", method: "REQUEST", revision: "1", state: .informational,
              sequence: 0, stamp: "20261113T090000Z", title: "Planning", location: "")
    }
}

/// Ask Mail on the device's calendar (P7-u3): the merged calendar over every account with one, Direct accounts
/// included, routed by `CalendarAccessRoute` instead of the Node membership, and each create on its own account.
@MainActor
final class AskMailCalendarWriterDirectTests: XCTestCase {
    private final class RecordingEventKit: AskMailCalendarWriting, @unchecked Sendable {
        var events: [AskMailCalendarItem] = []
        func addEvent(_ item: AskMailCalendarItem) async throws { events.append(item) }
        func addReminder(_ item: AskMailReminderItem) async throws {}
    }

    private let eventKit = RecordingEventKit()
    private let records = TransientCalendarRecords()
    private let item = AskMailCalendarItem(title: "LX 318", start: Date(timeIntervalSince1970: 1_800_000_000), end: nil, location: "ZRH", notes: nil)

    private func writer(_ core: DirectCalendarCore, isMember: Bool = false) async throws -> RoutingAskMailCalendarWriter {
        let built = try await core.service.mergedOverAllAccounts()
        let merged = try XCTUnwrap(built)
        let coordinator = CalendarCreateCoordinator(
            service: merged, stores: CalendarRecordStores(preferences: records, links: records),
            sleep: { _ in try await Task.sleep(for: .seconds(60)) })
        let plainpost = PlainpostCalendarAskMailWriter(service: merged, coordinator: coordinator, timezoneID: { "Europe/Zurich" })
        return RoutingAskMailCalendarWriter(plainpost: { plainpost }, isMember: { isMember }, eventKit: eventKit)
    }

    private func commands(_ core: DirectCalendarCore) -> [CoreAPIV1.CalendarCommand] {
        core.requests.compactMap { if case .calendarCommand(let command) = $0 { command } else { nil } }
    }

    func testAnOnlyDirectDeviceAddsToItsOwnCalendar() async throws {
        let core = DirectCalendarCore([("direct-a", "direct")])
        core.setConnections([DirectCalendarCore.connection(id: "conn-a", calendar: "work")], for: "direct-a")
        let writer = try await writer(core)

        let route = await writer.eventRoute()
        XCTAssertEqual(route, .plainpost(calendarID: "work", name: "Work", connectionID: "conn-a"), "no Plainpost Sync needed")
        try await writer.addEvent(item, expecting: route)

        XCTAssertEqual(commands(core).map(\.accountID), ["direct-a"])
        XCTAssertEqual(commands(core).first?.command.connectionID, "conn-a")
        XCTAssertEqual(commands(core).first?.command.create?.calendarID, "work")
        XCTAssertEqual(eventKit.events, [])
    }

    func testANodeWithoutCalendarStillLetsADirectAccountAdd() async throws {
        let core = DirectCalendarCore([("node-n", "node_backed"), ("direct-b", "direct")])
        core.setNodeEnabled(false)
        core.setConnections([DirectCalendarCore.connection(id: "conn-b", calendar: "home", name: "Home")], for: "direct-b")
        let writer = try await writer(core, isMember: true)

        let route = await writer.eventRoute()
        XCTAssertEqual(route, .plainpost(calendarID: "home", name: "Home", connectionID: "conn-b"))
        try await writer.addEvent(item)
        XCTAssertEqual(commands(core).map(\.accountID), ["direct-b"], "the create goes to the account holding the calendar")
        XCTAssertEqual(eventKit.events, [])
    }

    func testTheDefaultCalendarGoesThroughTheAccountHoldingIt() async throws {
        let core = DirectCalendarCore([("direct-a", "direct"), ("direct-b", "direct")])
        core.setConnections([DirectCalendarCore.connection(id: "conn-a", calendar: "home", name: "Home")], for: "direct-a")
        core.setConnections([DirectCalendarCore.connection(id: "conn-b", calendar: "work")], for: "direct-b")
        records.save(CalendarPreferences(defaultCalendarID: "work", updatedAt: Date()))
        let writer = try await writer(core)

        let route = await writer.eventRoute()
        XCTAssertEqual(route, .plainpost(calendarID: "work", name: "Work", connectionID: "conn-b"))
        try await writer.addEvent(item)
        XCTAssertEqual(commands(core).map(\.accountID), ["direct-b"])
        XCTAssertEqual(commands(core).first?.command.connectionID, "conn-b")
    }

    func testTwoAccountsSharingACalendarIDKeepTheApprovedOne() async throws {
        let core = DirectCalendarCore([("direct-a", "direct"), ("direct-b", "direct")])
        core.setConnections([DirectCalendarCore.connection(id: "conn-a", calendar: "work", writable: false)], for: "direct-a")
        core.setConnections([DirectCalendarCore.connection(id: "conn-b", calendar: "work")], for: "direct-b")
        let writer = try await writer(core)

        let route = await writer.eventRoute()
        XCTAssertEqual(route, .plainpost(calendarID: "work", name: "Work", connectionID: "conn-b"))
        do {
            try await writer.addEvent(item, expecting: .plainpost(calendarID: "work", name: "Work", connectionID: "conn-a"))
            XCTFail("another account's calendar of the same ID isn't what was approved")
        } catch {
            XCTAssertEqual(error as? AskMailCalendarError, .routeChanged)
        }
        XCTAssertEqual(commands(core).count, 0)
    }

    func testADirectAccountWithNoCalendarUsesAppleCalendar() async throws {
        let core = DirectCalendarCore([("direct-a", "direct")])
        let writer = try await writer(core)
        let route = await writer.eventRoute()
        XCTAssertEqual(route, .appleCalendar)
        try await writer.addEvent(item)
        XCTAssertEqual(eventKit.events.count, 1)
        XCTAssertEqual(commands(core).count, 0)
    }

    func testAnUnreadableDirectCalendarIsAnErrorThatNeverNamesPlainpostSync() async throws {
        let core = DirectCalendarCore([("direct-a", "direct")])
        core.setConnectionsFail(true)
        let writer = try await writer(core)
        do {
            try await writer.addEvent(item)
            XCTFail("the chat hears about it")
        } catch AskMailCalendarError.plainpostCalendar(let message) {
            XCTAssertEqual(message, "Your calendars couldn't be read right now. Try again in a moment.")
            XCTAssertFalse(message.contains("Plainpost Sync"))
        }
        XCTAssertEqual(eventKit.events, [], "never Apple Calendar instead")
    }

    func testWithNoCalendarBuiltItPreparesOneFirstWhateverTheMembership() async throws {
        var prepared = 0
        let writer = RoutingAskMailCalendarWriter(plainpost: { nil }, isMember: { false }, eventKit: eventKit, prepare: { prepared += 1 })
        try await writer.addEvent(item)
        XCTAssertEqual(prepared, 1, "a Direct account's calendar is built on first need too")
        XCTAssertEqual(eventKit.events.count, 1, "no account with a calendar: Apple Calendar")
    }
}

/// Invitation cards on Direct mail (P7-u3): a thread's invitations come from its mail account's calendar, a Direct
/// account's never wait on the Node's capability, and a Mac read's pending ingest goes to the writer once.
@MainActor
final class ThreadInvitationDirectAccountTests: XCTestCase {
    private func invitationReads(_ core: DirectCalendarCore) -> [CoreAPIV1.CalendarInvitations] {
        core.requests.compactMap { if case .calendarInvitations(let read) = $0 { read } else { nil } }
    }

    private func ingests(_ core: DirectCalendarCore) -> [CoreAPIV1.CalendarIngest] {
        core.requests.compactMap { if case .calendarIngest(let ingest) = $0 { ingest } else { nil } }
    }

    func testAMessageIsAskedOfItsOwnAccount() async throws {
        let core = DirectCalendarCore([("node-n", "node_backed"), ("direct-b", "direct")])
        let built = try await core.service.mergedOverAllAccounts()
        let merged = try XCTUnwrap(built)

        _ = try await merged.invitations(messageIDs: ["m-b"], accountID: "direct-b")
        _ = try await merged.invitations(messageIDs: ["m-x"], accountID: "not-a-calendar-account")
        XCTAssertEqual(invitationReads(core).map(\.accountID), ["direct-b"], "an uncovered account's mail asks nobody")

        _ = try await merged.invitations(messageIDs: ["m-n"], accountID: nil)
        XCTAssertEqual(invitationReads(core).last?.accountID, "node-n", "no account named: as before, the first")
    }

    func testADirectThreadShowsItsCardsWhenTheNodeHasNoCalendar() async throws {
        let core = DirectCalendarCore([("node-n", "node_backed"), ("direct-b", "direct")])
        core.setNodeEnabled(false)
        core.setInvitations([DirectCalendarCore.invitation("inv-1", message: "m-b")], for: "direct-b")
        let built = try await core.service.mergedOverAllAccounts()
        let merged = try XCTUnwrap(built)
        XCTAssertTrue(ThreadInvitationPresentation.hostsCards(authority: merged, availability: .disabled), "the Mac reader hosts it")

        let model = ThreadInvitationViewModel(service: merged, intents: CalendarResponseIntentStore())
        model.messageAccount = { _ in "direct-b" }
        await model.prepare(messageIDs: ["m-b"])
        model.stop()

        XCTAssertEqual(invitationReads(core).map(\.accountID), ["direct-b"])
        XCTAssertFalse(core.requests.contains { if case .calendarCapabilities = $0 { true } else { false } }, "the Node's capability isn't asked")
    }

    func testANodeThreadStillFollowsTheNodesCapability() async throws {
        let core = DirectCalendarCore([("node-n", "node_backed")])
        core.setNodeEnabled(false)
        let built = try await core.service.mergedOverAllAccounts()
        let merged = try XCTUnwrap(built)
        XCTAssertFalse(ThreadInvitationPresentation.hostsCards(authority: merged, availability: .disabled))
        XCTAssertFalse(ThreadInvitationPresentation.hostsCards(authority: nil, availability: .enabled))

        let model = ThreadInvitationViewModel(service: merged, intents: CalendarResponseIntentStore())
        model.messageAccount = { _ in "node-n" }
        await model.prepare(messageIDs: ["m-n"])
        XCTAssertTrue(model.cards.isEmpty)
        XCTAssertEqual(invitationReads(core).count, 0, "a Node without Calendar reads no invitations")
    }

    func testARefusedIngestIsRetriedOnTheNextRead() async throws {
        let core = DirectCalendarCore([("direct-b", "direct")])
        core.setPendingIngest(["m-old"], for: "direct-b")
        core.setRefuseIngest(true)
        let built = try await core.service.mergedOverAllAccounts()
        let merged = try XCTUnwrap(built)
        _ = try await merged.invitations(messageIDs: ["m-old"], accountID: "direct-b")
        let deadline = Date().addingTimeInterval(5)
        while ingests(core).isEmpty, Date() < deadline { try await Task.sleep(for: .milliseconds(10)) }
        try await Task.sleep(for: .milliseconds(100))
        core.setRefuseIngest(false)
        _ = try await merged.invitations(messageIDs: ["m-old"], accountID: "direct-b")
        while ingests(core).count < 2, Date() < deadline { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(ingests(core).count, 2, "a transient writer failure must not hide invitations until relaunch")
    }

    func testAReadersPendingIngestGoesToTheWriterOnce() async throws {
        let core = DirectCalendarCore([("direct-b", "direct")])
        core.setPendingIngest(["m-old"], for: "direct-b")
        let built = try await core.service.mergedOverAllAccounts()
        let merged = try XCTUnwrap(built)

        _ = try await merged.invitations(messageIDs: ["m-old", "m-new"], accountID: "direct-b")
        let deadline = Date().addingTimeInterval(5)
        while ingests(core).isEmpty, Date() < deadline { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(ingests(core).map(\.accountID), ["direct-b"])
        XCTAssertEqual(ingests(core).first?.messageIDs, ["m-old"])

        _ = try await merged.invitations(messageIDs: ["m-old"], accountID: "direct-b")
        try await Task.sleep(for: .milliseconds(100))
        XCTAssertEqual(ingests(core).count, 1, "the writer's markers bound repeats; the app sends each message once")
    }
}
