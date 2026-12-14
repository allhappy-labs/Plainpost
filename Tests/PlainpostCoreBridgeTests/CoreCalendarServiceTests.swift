import Foundation
import PlainpostAccountRuntime
@testable import PlainpostCoreBridge
import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest

/// The device-wide calendar over the core (phase 7 plan, decision 4; P7-b1), shared by both apps: the per-account
/// `CalendarServing` it hands out (one instance per account until invalidated, generation fencing, one call at a time
/// per account, receipts published once and from `calendarChanged`), the merged reads, the route-dependent configure
/// and sending mailboxes, the generated core-api types → `NodeCalendar*` values, and the core's refusals in the Node
/// client's terms. A scripted transport drives the logic; a real core (no engine registered yet) proves the bridge's
/// envelopes and the unavailable answers end to end.
final class CoreCalendarServiceTests: XCTestCase {
    // MARK: Scripted transport

    /// Answers each request with `answer`, recording the requests and how many ran at once.
    private final class Script: @unchecked Sendable {
        private let lock = NSLock()
        private var requests: [CoreAPIV1.Request] = []
        private var running = 0
        private(set) var maximumRunning = 0
        var answer: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope

        init(_ answer: @escaping @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope) { self.answer = answer }

        var recorded: [CoreAPIV1.Request] { lock.withLock { requests } }

        func run(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
            lock.withLock {
                requests.append(request)
                running += 1
                maximumRunning = max(maximumRunning, running)
            }
            defer { lock.withLock { running -= 1 } }
            return try await answer(request)
        }

        var transport: CoreCalendarTransport {
            CoreCalendarTransport(call: { try await self.run($0) }, submit: { try await self.run($0) })
        }
    }

    private static func ok(_ result: CoreAPIV1.Result) -> CoreAPIV1.ResponseEnvelope { .init(ok: true, result: result) }

    private static func problem(_ category: CoreAPIV1.CalendarWireProblemCategory, _ code: CoreAPIV1.CalendarWireProblemCode? = nil) -> CoreAPIV1.ResponseEnvelope {
        .init(ok: false, error: .init(code: .calendarFailed, message: "refused", calendarProblem: .init(category: category, code: code)))
    }

    private static func access(_ accountID: String, _ route: CoreAPIV1.CalendarRoute) -> CoreAPIV1.ResponseEnvelope {
        ok(.calendarAccessResult(.init(accountID: accountID, route: route, state: .ready)))
    }

    private static func wireEvent(_ id: String, response: CoreAPIV1.CalendarWireResponse? = .accepted) -> CoreAPIV1.CalendarWireEvent {
        .init(
            id: id, revision: "r1", sequence: 3, stamp: "20261112T090000Z", title: "Planning", location: "Room 1", notes: "Agenda",
            start: .init(kind: .dateTime, value: "2026-11-12T10:00:00", timezone: "Europe/Berlin"),
            end: .init(kind: .dateTime, value: "2026-11-12T11:00:00", timezone: "Europe/Berlin"),
            recurring: false, cancelled: false, attendeeAddress: "me@example.com", response: response,
            canEditOccurrence: true, canEditSeries: false, canRespond: true, disabledReason: "", threadID: "t1", messageID: "m1",
            providerLink: "https://calendar.example/e1", connectionID: "conn1", calendarID: "cal1", recurrenceID: "", organizer: "boss@example.com",
            conferenceURL: "https://meet.example/abc")
    }

    private static func wireReceipt(_ operationID: String, _ calendar: CoreAPIV1.CalendarWireStepState = .confirmed) -> CoreAPIV1.CalendarWireReceipt {
        .init(operationID: operationID, owner: .email, calendar: calendar, delivery: .pending, code: "", eventID: "e1", revision: "r2")
    }

    private static let wireConnection = CoreAPIV1.CalendarWireConnection(
        id: "conn1", generation: 4, kind: .caldav, sendingMailbox: "box", attendeeAddress: "me@example.com", delivery: .caldavServer, enabled: true,
        calendars: [.init(id: "cal1", name: "Work", color: "#3366ff", timezone: "Europe/Berlin", writable: true, scheduling: true, meet: false)])

    private static let window = NodeCalendarWindow(start: "2026-11-09T00:00:00Z", end: "2026-11-16T00:00:00Z", timezone: "Europe/Berlin")

    // MARK: Accounts and fencing

    func testAnAccountIsSharedUntilInvalidated() async throws {
        let script = Script { _ in Self.problem(.unavailable) }
        let service = CoreCalendarService(transport: script.transport)
        let first = await service.account("acc_a")
        let again = await service.account("acc_a")
        XCTAssertTrue(first === again, "every surface shares one account instance")
        let other = await service.account("acc_b")
        XCTAssertFalse(first === other)

        await service.invalidate(accountID: "acc_a")
        let fresh = await service.account("acc_a")
        XCTAssertFalse(first === fresh, "an invalidated account is never handed out again")
        do {
            _ = try await first.connections()
            XCTFail("an invalidated account answered")
        } catch is CancellationError {}

        // Invalidating directly is honoured too.
        await fresh.invalidate()
        let third = await service.account("acc_a")
        XCTAssertFalse(fresh === third)

        await service.invalidate()
        let fourth = await service.account("acc_b")
        XCTAssertFalse(other === fourth, "invalidate() ends every account")
    }

    func testAnAnswerAfterInvalidationIsDropped() async throws {
        let gate = AsyncStream<Void>.makeStream()
        let started = AsyncStream<Void>.makeStream()
        let script = Script { request in
            started.continuation.yield()
            for await _ in gate.stream { break }
            return Self.ok(.calendarEventResult(.init(event: Self.wireEvent("e1"))))
        }
        let service = CoreCalendarService(transport: script.transport)
        let account = await service.account("acc_a")
        let read = Task { try await account.event(id: "e1") }
        for await _ in started.stream { break }
        await service.invalidate()
        gate.continuation.yield()
        do {
            _ = try await read.value
            XCTFail("an answer that arrived after invalidate() was used")
        } catch is CancellationError {}
    }

    func testOneCallAtATimePerAccount() async throws {
        let script = Script { request in
            try await Task.sleep(for: .milliseconds(20))
            guard case .calendarEvent(let event) = request else { return Self.problem(.invalidRequest) }
            return Self.ok(.calendarEventResult(.init(event: Self.wireEvent(event.eventID))))
        }
        let service = CoreCalendarService(transport: script.transport)
        let account = await service.account("acc_a")
        try await withThrowingTaskGroup(of: NodeCalendarEvent.self) { group in
            for index in 0..<5 { group.addTask { try await account.event(id: "e\(index)") } }
            var ids: Set<String> = []
            for try await event in group { ids.insert(event.id) }
            XCTAssertEqual(ids, ["e0", "e1", "e2", "e3", "e4"])
        }
        XCTAssertEqual(script.maximumRunning, 1, "an account's calls are serialized")
    }

    // MARK: Values

    func testGeneratedTypesBecomeNodeCalendarValues() async throws {
        let script = Script { request in
            switch request {
            case .calendarConnections(let read):
                XCTAssertEqual(read.accountIDs, ["acc_a"])
                return Self.ok(.calendarConnectionsResult(.init(accounts: [.init(accountID: "acc_a", route: .direct, connections: [Self.wireConnection])])))
            case .calendarEvent(let read):
                XCTAssertEqual(read.accountID, "acc_a")
                return Self.ok(.calendarEventResult(.init(event: Self.wireEvent(read.eventID, response: nil))))
            case .calendarInvitations(let read):
                XCTAssertEqual(read.messageIDs, ["m1"])
                return Self.ok(.calendarInvitationsResult(.init(invitations: [.init(
                    id: "inv1", eventID: "ev1", messageID: "m1", uid: "uid1", organizer: "boss@example.com", attendeeAddress: "me@example.com",
                    recurrenceID: "", method: "REQUEST", revision: "r1", state: .actionable, sequence: 2, stamp: "20261112T090000Z",
                    title: "Planning", location: "", start: .init(kind: .date, value: "2026-11-12", timezone: ""), end: nil,
                    meetingURL: nil, calendarEventID: "e1")])))
            case .calendarCapabilities(let read):
                XCTAssertEqual(read.accountID, "acc_a")
                return Self.ok(.calendarCapabilitiesResult(.init(enabled: true, version: 1, providers: [.google, .caldav], google: .init(configured: true, clientID: "client"))))
            default:
                return Self.problem(.invalidRequest)
            }
        }
        let account = await CoreCalendarService(transport: script.transport).account("acc_a")

        let connections = try await account.connections()
        XCTAssertEqual(connections, [NodeCalendarConnection(
            id: "conn1", generation: 4, kind: .caldav, sendingMailbox: "box", attendeeAddress: "me@example.com", delivery: .caldavServer, enabled: true,
            calendars: [NodeCalendarCollection(id: "cal1", name: "Work", color: "#3366ff", timezone: "Europe/Berlin", writable: true, scheduling: true, meet: false)])])

        let event = try await account.event(id: "e9")
        XCTAssertEqual(event.id, "e9")
        XCTAssertEqual(event.response, .none, "an absent response is the views' none")
        XCTAssertEqual(event.start, NodeCalendarTime(kind: .dateTime, value: "2026-11-12T10:00:00", timezone: "Europe/Berlin"))
        XCTAssertEqual(event.sequence, 3)
        XCTAssertEqual(event.conferenceURL, "https://meet.example/abc")
        XCTAssertEqual(event.connectionID, "conn1")
        XCTAssertEqual(event.calendarID, "cal1")

        let invitations = try await account.invitations(messageIDs: ["m1"])
        XCTAssertEqual(invitations.first?.state, .actionable)
        XCTAssertEqual(invitations.first?.start, NodeCalendarTime(kind: .date, value: "2026-11-12", timezone: ""))
        XCTAssertNil(invitations.first?.end)
        XCTAssertEqual(invitations.first?.calendarEventID, "e1")

        let capabilities = try await account.capabilities()
        XCTAssertEqual(capabilities, NodeCalendarCapabilities(version: 1, providers: [.google, .caldav], enabled: true, google: .init(clientID: "client")))
    }

    func testTheAccountWindowIsWholeAndRefreshesFirst() async throws {
        let script = Script { request in
            switch request {
            case .calendarRefresh(let refresh):
                XCTAssertEqual(refresh.accountIDs, ["acc_a"])
                XCTAssertEqual(refresh.window?.timezone, "Europe/Berlin")
                XCTAssertEqual(refresh.subscribe, true, "the week's refresh subscribes the window (P7-n1)")
                return Self.ok(.calendarRefreshResult(.init(accounts: [.init(accountID: "acc_a", route: .node, stale: false)])))
            case .calendarWindow(let read):
                XCTAssertEqual(read.accountIDs, ["acc_a"])
                XCTAssertTrue(read.showDeclined, "the week filters declined events itself")
                XCTAssertNil(read.hidden)
                return Self.ok(.calendarWindowResult(.init(
                    events: [.init(accountID: "acc_a", color: "#3366ff", startInstant: 1, endInstant: 2, event: Self.wireEvent("e1"))],
                    accounts: [.init(accountID: "acc_a", route: .node, stale: true, refreshedAt: "2026-11-12T09:00:00Z", coverage: "complete")])))
            default:
                return Self.problem(.invalidRequest)
            }
        }
        let account = await CoreCalendarService(transport: script.transport).account("acc_a")
        let snapshot = try await account.window(.init(window: Self.window, cursor: "", refresh: true))
        XCTAssertEqual(snapshot.events.map(\.id), ["e1"])
        XCTAssertEqual(snapshot.window, Self.window)
        XCTAssertEqual(snapshot.coverage, "complete")
        XCTAssertEqual(snapshot.refreshedAt, "2026-11-12T09:00:00Z")
        XCTAssertEqual(snapshot.nextCursor, "", "the core pages the Node's window itself")
        XCTAssertEqual(script.recorded.map(Self.kind), ["CalendarRefresh", "CalendarWindow"])

        _ = try await account.window(.init(window: Self.window, cursor: ""))
        XCTAssertEqual(script.recorded.map(Self.kind).suffix(1), ["CalendarWindow"], "a read without refresh only reads")

        do {
            _ = try await account.window(.init(window: Self.window, cursor: "elsewhere"))
            XCTFail("a cursor this service never handed out was read")
        } catch NodeCalendarError.snapshotChanged {}
    }

    func testTheMergedWindowKeepsEveryAccountsState() async throws {
        let script = Script { request in
            guard case .calendarWindow(let read) = request else { return Self.problem(.invalidRequest) }
            XCTAssertEqual(read.accountIDs, ["acc_a", "acc_b"])
            XCTAssertEqual(read.hidden, [.init(accountID: "acc_b", calendarID: "cal9")])
            XCTAssertFalse(read.showDeclined)
            return Self.ok(.calendarWindowResult(.init(
                events: [.init(accountID: "acc_a", color: "#ff0000", startInstant: 1_762_938_000_000, endInstant: 1_762_941_600_000, event: Self.wireEvent("e1")),
                         .init(accountID: "acc_a", color: "#ff0000", startInstant: 1_762_905_600_000, endInstant: 1_762_992_000_000, startDay: "2026-11-12", endDay: "2026-11-13", event: Self.wireEvent("e2"))],
                accounts: [.init(accountID: "acc_a", route: .direct, stale: false),
                           .init(accountID: "acc_b", route: .node, stale: true, problem: .init(category: .unavailable))])))
        }
        let service = CoreCalendarService(transport: script.transport)
        let merged = try await service.mergedWindow(accountIDs: ["acc_a", "acc_b"], window: Self.window, hidden: [(accountID: "acc_b", calendarID: "cal9")], showDeclined: false)
        XCTAssertEqual(merged.events.map(\.event.id), ["e1", "e2"])
        XCTAssertEqual(merged.events[1].startDay, "2026-11-12")
        XCTAssertEqual(merged.events[0].color, "#ff0000")
        XCTAssertEqual(merged.accounts.map(\.accountID), ["acc_a", "acc_b"])
        XCTAssertEqual(merged.accounts[1].problem, .init(category: .unavailable), "one route's failure marks only its accounts")
    }

    // MARK: Errors

    func testRefusalsKeepTheNodeClientsTerms() async throws {
        let cases: [(CoreAPIV1.ResponseEnvelope, NodeCalendarError)] = [
            (Self.problem(.conflict, .targetCalendarRequired), .targetCalendarRequired),
            (Self.problem(.conflict, .snapshotChanged), .snapshotChanged),
            (Self.problem(.conflict, .calendarIndexPending), .calendarIndexPending),
            (Self.problem(.conflict), .conflict),
            (Self.problem(.unauthorized), .unauthorized),
            (Self.problem(.unavailable), .unavailable),
            (Self.problem(.invalidRequest), .invalidResponse),
            (Self.problem(.notFound), .invalidResponse),
            (.init(ok: false, error: .init(code: .invalidRequest, message: "bounds")), .invalidResponse),
            (.init(ok: false, error: .init(code: .closed, message: "closed")), .unavailable),
            (Self.ok(.calendarAccessResult(.init(accountID: "acc_a", route: .node, state: .ready))), .invalidResponse),
        ]
        for (answer, expected) in cases {
            let account = await CoreCalendarService(transport: Script { _ in answer }.transport).account("acc_a")
            do {
                _ = try await account.event(id: "e1")
                XCTFail("\(answer) answered")
            } catch let error as NodeCalendarError {
                XCTAssertEqual(error, expected, "\(answer)")
            }
        }
        let capabilities = await CoreCalendarService(transport: Script { _ in Self.problem(.notFound) }.transport).account("acc_a")
        do {
            _ = try await capabilities.capabilities()
            XCTFail("a missing calendar answered capabilities")
        } catch NodeCalendarError.unsupported {}
        let version = await CoreCalendarService(transport: Script { _ in
            Self.ok(.calendarCapabilitiesResult(.init(enabled: true, version: 2, providers: [], google: .init(configured: false))))
        }.transport).account("acc_a")
        do {
            _ = try await version.capabilities()
            XCTFail("an unknown calendar version was used")
        } catch NodeCalendarError.unsupported {}
        // A merged read keeps the core's own terms.
        let service = CoreCalendarService(transport: Script { _ in Self.problem(.unavailable) }.transport)
        do {
            _ = try await service.connections(accountIDs: ["acc_a"])
            XCTFail("a refused merged read answered")
        } catch CoreCalendarFailure.calendar(let problem) {
            XCTAssertEqual(problem.category, .unavailable)
        }
        let busy = CoreCalendarService(transport: Script { _ in .init(ok: false, error: .init(code: .calendarBusy, message: "busy", calendarBusy: .init(steps: 3))) }.transport)
        do {
            _ = try await busy.refresh(accountIDs: ["acc_a"])
            XCTFail("a busy refresh answered")
        } catch CoreCalendarFailure.busy(let steps) {
            XCTAssertEqual(steps, 3)
        }
    }

    // MARK: Commands and receipts

    func testCommandsAndReceiptsArePublishedOnce() async throws {
        let script = Script { request in
            switch request {
            case .calendarCommand(let command):
                XCTAssertEqual(command.accountID, "acc_a")
                XCTAssertEqual(command.command.response, .declined)
                XCTAssertEqual(command.command.generation, 4)
                return Self.ok(.calendarCommandResult(.init(receipt: Self.wireReceipt(command.command.operationID, .pending))))
            case .calendarReceipts(let read):
                return Self.ok(.calendarReceiptsResult(.init(
                    receipts: read.operationIDs.filter { $0 != "op-unknown" }.map { Self.wireReceipt($0) },
                    unknownOperationIDs: read.operationIDs.filter { $0 == "op-unknown" }, abandonedOperationIDs: [])))
            default:
                return Self.problem(.invalidRequest)
            }
        }
        let service = CoreCalendarService(transport: script.transport)
        let account = await service.account("acc_a")
        let updates = await account.receiptUpdates()
        var iterator = updates.makeAsyncIterator()
        // The views hold it as `any CalendarServing`: the same stream, not the protocol's empty default.
        let serving: any CalendarServing = account
        var servingIterator = await serving.receiptUpdates().makeAsyncIterator()

        let response = NodeCalendarCommand(operationID: "op-1", connectionID: "conn1", generation: 4, eventID: "e1", invitationID: "", revision: "r1", scope: .occurrence, response: .declined)
        let receipt = try await account.submit(response)
        XCTAssertEqual(receipt.calendar, .pending)
        let first = await iterator.next()
        XCTAssertEqual(first?.operationID, "op-1")
        XCTAssertEqual(first?.calendar, .pending)
        let seenThroughTheProtocol = await servingIterator.next()
        XCTAssertEqual(seenThroughTheProtocol?.operationID, "op-1")

        // The core announces the operation settled: the receipt is re-read and published, without a poll.
        await service.calendarChanged(.init(accountID: "acc_a", scope: .receipts, operationIDs: ["op-1"]))
        let settled = await iterator.next()
        XCTAssertEqual(settled?.calendar, .confirmed)

        // The same receipt again isn't published twice; an unknown operation is the Node client's unknownOperation,
        // and the known one beside it is still published.
        do {
            _ = try await account.receipts(operationIDs: ["op-1", "op-2", "op-unknown"])
            XCTFail("an unknown operation answered")
        } catch NodeCalendarError.unknownOperation {}
        let next = await iterator.next()
        XCTAssertEqual(next?.operationID, "op-2")

        // Another account's change, or another scope, re-reads nothing.
        let reads = script.recorded.count
        await service.calendarChanged(.init(accountID: "acc_b", scope: .receipts, operationIDs: ["op-9"]))
        await service.calendarChanged(.init(accountID: "acc_a", scope: .window))
        XCTAssertEqual(script.recorded.count, reads)

        // A response of none can't go on the wire.
        do {
            _ = try await account.submit(NodeCalendarCommand(operationID: "op-3", connectionID: "conn1", generation: 4, eventID: "e1", invitationID: "", revision: "r1", scope: .occurrence, response: NodeCalendarParticipation.none))
            XCTFail("a response of none was sent")
        } catch NodeCalendarError.invalidResponse {}

        await account.invalidate()
        let ended = await iterator.next()
        XCTAssertNil(ended, "invalidation finishes the receipt stream")
    }

    func testChangesReachEveryListener() async throws {
        let service = CoreCalendarService(transport: Script { _ in Self.problem(.unavailable) }.transport)
        let changes = await service.changes()
        var iterator = changes.makeAsyncIterator()
        service.coreEvent(.calendarChanged(.init(accountID: "acc_a", scope: .window)))
        let change = await iterator.next()
        XCTAssertEqual(change, CoreCalendarChange(accountID: "acc_a", scope: .window))
        await service.calendarChanged(.init(accountID: "acc_b", scope: .receipts, operationIDs: ["op-1", "op-2"]))
        let receipts = await iterator.next()
        XCTAssertEqual(receipts, CoreCalendarChange(accountID: "acc_b", scope: .receipts, operationIDs: ["op-1", "op-2"]))
    }

    // MARK: Routes

    func testConfigureFollowsTheAccountsRoute() async throws {
        let caldav = NodeCalendarConnectionCommand(
            operationID: "op-c", expectedGeneration: 0, kind: .caldav,
            configuration: .init(caldav: .init(endpoint: "https://dav.example", username: "me", password: "calendar-password", approvedRedirectOrigins: [])),
            sendingMailboxID: "box", attendeeAddress: "me@example.com")
        let google = NodeCalendarConnectionCommand(
            operationID: "op-g", connectionID: "conn1", expectedGeneration: 2, kind: .google,
            configuration: .init(google: .init(authorizationCode: "code", codeVerifier: "verifier", clientID: "client", redirectURI: "http://127.0.0.1/cb")))
        for route in [CoreAPIV1.CalendarRoute.node, .direct] {
            let script = Script { request in
                switch request {
                case .calendarAccess(let read): return Self.access(read.accountID, route)
                case .calendarConfigure(let configure):
                    let operationID: String = switch configure.command {
                    case .node(let node): node.command.operationID
                    case .caldav(let caldav): caldav.operationID
                    case .googleExistingGrant(let google): google.operationID
                    case .googleGrant(let google): google.operationID
                    }
                    return Self.ok(.calendarConnectionResult(.init(operationID: operationID, connection: Self.wireConnection, state: .confirmed, code: .noCalendars)))
                default: return Self.problem(.invalidRequest)
                }
            }
            let account = await CoreCalendarService(transport: script.transport).account("acc_a")
            let result = try await account.configure(caldav)
            XCTAssertEqual(result.operationID, "op-c")
            XCTAssertEqual(result.code, .noCalendars)
            XCTAssertEqual(result.connection.generation, 4)
            _ = try await account.configure(google)
            // A Direct account's Google without a code: the calendar grant it already holds.
            _ = try await account.configure(.init(operationID: "op-h", expectedGeneration: 0, kind: .google, configuration: .init()))
            let commands = script.recorded.compactMap { request -> CoreAPIV1.CalendarConfigureCommand? in
                guard case .calendarConfigure(let configure) = request else { return nil }
                XCTAssertEqual(configure.accountID, "acc_a")
                return configure.command
            }
            switch route {
            case .node:
                guard case .node(let first) = commands.first, case .node(let second) = commands[1] else { return XCTFail("\(commands)") }
                XCTAssertEqual(first.command.configuration.caldav?.password, "calendar-password")
                XCTAssertEqual(first.command.sendingMailboxID, "box")
                XCTAssertEqual(second.command.configuration.google?.authorizationCode, "code")
            case .direct:
                // The consent's code is a new calendar grant (SPEC-H 8.1); the client is the core's registered one.
                guard case .caldav(let first) = commands.first, case .googleGrant(let second) = commands[1],
                      case .googleExistingGrant(let third) = commands.last else { return XCTFail("\(commands)") }
                XCTAssertEqual(first.caldav, .init(endpoint: "https://dav.example", username: "me", password: "calendar-password", approvedRedirectOrigins: []))
                XCTAssertEqual(second.connectionID, "conn1")
                XCTAssertEqual(second.expectedGeneration, 2)
                XCTAssertEqual(second.authorization, .init(authorizationCode: "code", codeVerifier: "verifier", redirectURI: "http://127.0.0.1/cb"))
                XCTAssertEqual(third.operationID, "op-h")
                XCTAssertNil(third.connectionID)
            }
        }
    }

    func testSendingMailboxesFollowTheAccountsRoute() async throws {
        let script = Script { request in
            guard case .calendarAccess(let read) = request else { return Self.problem(.invalidRequest) }
            return read.accountID == "acc_node" ? Self.access(read.accountID, .node) : Self.access(read.accountID, .direct)
        }
        let source = CoreCalendarSendingMailboxSource(
            node: { [CalendarSendingMailbox(id: "node-\($0)", name: "Drafts")] },
            direct: { [CalendarSendingMailbox(id: "direct-\($0)", name: "me@example.com")] })
        let service = CoreCalendarService(transport: script.transport, sendingMailboxes: source)
        let node = await service.sendingMailboxes(accountID: "acc_node")
        XCTAssertEqual(node.map(\.id), ["node-acc_node"])
        let direct = await service.sendingMailboxes(accountID: "acc_direct")
        XCTAssertEqual(direct.map(\.id), ["direct-acc_direct"])
        let unknown = CoreCalendarService(transport: Script { _ in Self.problem(.unavailable) }.transport, sendingMailboxes: source)
        let none = await unknown.sendingMailboxes(accountID: "acc_node")
        XCTAssertEqual(none, [], "an account whose route can't be read has no sending mailboxes")
    }

    // MARK: A real core

    /// The bridge's envelopes over the Direct device engine on a fresh writer core.
    func testARealCoreAnswersThroughTheBridge() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("calendar-service-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        defer { core.close() }
        try core.registerAccount(.init(accountID: "acc_me", email: "me@example.com", username: "me@example.com",
            servers: .init(imap: .init(host: "imap.example.com", port: 993, security: .ssl), smtp: .init(host: "smtp.example.com", port: 465, security: .implicitTLS)),
            authKind: .password, secretRefs: .init(
                imapPassword: .init(accountID: "acc_me", kind: .imapPassword), smtpPassword: .init(accountID: "acc_me", kind: .smtpPassword))))
        let service = CoreCalendarService(transport: CoreCalendarTransport(
            call: { try core.calendarCall($0) },
            submit: { try await core.calendarSubmit($0) }))

        let access = try await service.access(accountID: "acc_me")
        XCTAssertEqual(access.route, .direct, "an account without a source row is implicitly Direct")
        XCTAssertEqual(access.state, .connect)

        let merged = try await service.mergedWindow(accountIDs: ["acc_me"], window: Self.window, showDeclined: false)
        XCTAssertEqual(merged.events, [])
        XCTAssertNil(merged.accounts.first?.problem)

        let account = await service.account("acc_me")
        let connections = try await account.connections()
        XCTAssertEqual(connections, [])
        let capabilities = try await account.capabilities()
        XCTAssertTrue(capabilities.enabled)
        XCTAssertEqual(capabilities.providers, [.caldav])
        do {
            _ = try await service.refresh(accountIDs: ["acc_me"])
        } catch {
            XCTFail("a refresh answers each account's state: \(error)")
        }
    }

    // MARK: P7-u1 review items

    /// The core's `forbidden` is the Node's 403: authorization, not an outage (P7-b1 review).
    func testForbiddenIsUnauthorized() async throws {
        let account = await CoreCalendarService(transport: Script { _ in .init(ok: false, error: .init(code: .forbidden, message: "role")) }.transport).account("acc_a")
        do {
            _ = try await account.event(id: "e1")
            XCTFail("a forbidden read answered")
        } catch NodeCalendarError.unauthorized {}
    }

    /// The core's events reach `changes()` in the order they came (P7-b1 review: one Task per event could reorder them).
    func testChangesKeepTheCoresOrder() async throws {
        let service = CoreCalendarService(transport: Script { _ in Self.problem(.unavailable) }.transport)
        let changes = await service.changes()
        let scopes: [CoreAPIV1.CalendarChangedScope] = [.window, .receipts, .connections, .invitations, .access]
        let sent = (0..<200).map { CoreAPIV1.CalendarChanged(accountID: "acc_\($0)", scope: scopes[$0 % scopes.count]) }
        for changed in sent { service.coreEvent(.calendarChanged(changed)) }
        var received: [String] = []
        for await change in changes {
            received.append(change.accountID)
            if received.count == sent.count { break }
        }
        XCTAssertEqual(received, sent.map(\.accountID))
    }

    /// `changes(accountIDs:)` hears only its accounts; an account's `calendarChanges()` only its own.
    func testAnAccountsChangesAreItsOwn() async throws {
        let service = CoreCalendarService(transport: Script { _ in Self.problem(.unavailable) }.transport)
        let account = await service.account("acc_a")
        var mine = await account.calendarChanges().makeAsyncIterator()
        service.coreEvent(.calendarChanged(.init(accountID: "acc_b", scope: .window)))
        service.coreEvent(.calendarChanged(.init(accountID: "acc_a", scope: .invitations)))
        let change = await mine.next()
        XCTAssertEqual(change, CoreCalendarChange(accountID: "acc_a", scope: .invitations))
    }

    /// The core answers a lost or unreadable answer as `calendar_failed{unavailable}`, like a send that never left
    /// (P7-n1 review). The operation is read back: admitted → its receipt; unknown → unavailable (resend the same
    /// operation); in neither list → `deliveryUncertain`, so a resave never makes a second event.
    func testAFailedSubmitIsReadBackBeforeItIsCalledFailed() async throws {
        let create = NodeCalendarCommand(
            operationID: "op-lost", connectionID: "conn1", generation: 4, eventID: "", invitationID: "", revision: "", scope: .occurrence,
            create: .init(calendarID: "cal1", title: "Planning", location: "", notes: "",
                          start: .init(kind: .date, value: "2027-01-01", timezone: "UTC"), end: .init(kind: .date, value: "2027-01-02", timezone: "UTC"),
                          repeat: .none, guests: [], conference: .none))
        func account(receipts: CoreAPIV1.ResponseEnvelope) async -> CoreCalendarAccount {
            await CoreCalendarService(transport: Script { request in
                switch request {
                case .calendarCommand: return Self.problem(.unavailable)
                case .calendarReceipts: return receipts
                default: return Self.problem(.invalidRequest)
                }
            }.transport).account("acc_a")
        }
        let neither = await account(receipts: Self.ok(.calendarReceiptsResult(.init(receipts: [], unknownOperationIDs: [], abandonedOperationIDs: []))))
        do {
            _ = try await neither.submit(create)
            XCTFail("a send that may have arrived answered")
        } catch NodeCalendarError.deliveryUncertain {}

        let unreadable = await account(receipts: Self.problem(.unavailable))
        do {
            _ = try await unreadable.submit(create)
            XCTFail("a send whose fate can't be read answered")
        } catch NodeCalendarError.deliveryUncertain {}

        let unknown = await account(receipts: Self.ok(.calendarReceiptsResult(.init(receipts: [], unknownOperationIDs: ["op-lost"], abandonedOperationIDs: []))))
        do {
            _ = try await unknown.submit(create)
            XCTFail("a send that never reached the core answered")
        } catch NodeCalendarError.unavailable {}

        let admitted = await account(receipts: Self.ok(.calendarReceiptsResult(.init(receipts: [Self.wireReceipt("op-lost", .pending)], unknownOperationIDs: [], abandonedOperationIDs: []))))
        let receipt = try await admitted.submit(create)
        XCTAssertEqual(receipt.operationID, "op-lost")
        XCTAssertEqual(receipt.calendar, .pending)
    }

    /// A lost answer to a Node setup is "Finishing setup…", not "Couldn't reach…" (P7-n1 review); a Direct setup's
    /// unavailable stays unavailable.
    func testALostNodeSetupIsStillFinishing() async throws {
        let command = NodeCalendarConnectionCommand(
            operationID: "op-c", connectionID: nil, expectedGeneration: 0, kind: .caldav,
            configuration: .init(caldav: .init(endpoint: "https://dav.example", username: "me", password: "pw", approvedRedirectOrigins: [])),
            sendingMailboxID: "box", attendeeAddress: "me@example.com")
        for route in [CoreAPIV1.CalendarRoute.node, .direct] {
            let account = await CoreCalendarService(transport: Script { request in
                switch request {
                case .calendarAccess: return Self.access("acc_a", route)
                case .calendarConfigure: return Self.problem(.unavailable)
                default: return Self.problem(.invalidRequest)
                }
            }.transport).account("acc_a")
            do {
                _ = try await account.configure(command)
                XCTFail("a lost setup answered")
            } catch let error as NodeCalendarError {
                XCTAssertEqual(error, route == .node ? .deliveryUncertain : .unavailable, "\(route)")
            }
        }
    }

    // MARK: The merged calendar (P7-u1)

    func testTheNodeAccountsAreTheNodeBackedOnesInIDOrder() async throws {
        let service = CoreCalendarService(transport: Script { request in
            guard case .mailSources = request else { return Self.problem(.invalidRequest) }
            return Self.ok(.mailSourcesResult(.init(sources: [
                .init(accountID: "acc_c", source: "node_backed", mode: "fallback", nodeID: "n1", generation: 1),
                .init(accountID: "acc_b", source: "direct", generation: 1),
                .init(accountID: "acc_a", source: "node_backed", mode: "node", nodeID: "n1", generation: 1),
            ])))
        }.transport)
        let ids = try await service.nodeAccountIDs()
        XCTAssertEqual(ids, ["acc_a", "acc_c"], "the Node's calendar account (the core's representative) comes first")
    }

    /// A mail source the registry doesn't know (an `acc_` account older builds left behind when the account came back
    /// under its `acc2_` ID, or one being deleted) has no calendar: listed, it showed as a "Mail Account" section and its
    /// leftover Google connections as duplicates the core never repairs (it refuses an unknown account). When the
    /// registry can't be read, the sources are the answer as before.
    private static func registered(_ id: String) -> CoreAPIV1.RegistryAccount {
        .init(accountID: id, scope: "personal", email: "\(id)@example.com", displayName: id, username: id, authKind: .password,
              authState: .ok, origin: .device, createdAt: 0, updatedAt: 0)
    }

    func testOnlyRegisteredAccountsHaveACalendar() async throws {
        let sources: [CoreAPIV1.MailSourceRow] = [
            .init(accountID: "acc2_a", source: "direct", generation: 1),
            .init(accountID: "acc_old_gmail_com", source: "direct", generation: 1),
            .init(accountID: "acc2_n", source: "node_backed", mode: "node", nodeID: "n1", generation: 1),
            .init(accountID: "acc_old_node", source: "node_backed", mode: "node", nodeID: "n1", generation: 1),
        ]
        let service = CoreCalendarService(transport: Script { request in
            switch request {
            case .mailSources: return Self.ok(.mailSourcesResult(.init(sources: sources)))
            case .accounts: return Self.ok(.accountsResult(.init(loaded: true, accounts: [Self.registered("acc2_a"), Self.registered("acc2_n")])))
            default: return Self.problem(.invalidRequest)
            }
        }.transport)
        let accounts = try await service.calendarAccounts()
        XCTAssertEqual(accounts, [.init(accountID: "acc2_n", route: .node), .init(accountID: "acc2_a", route: .direct)])

        let unreadRegistry = CoreCalendarService(transport: Script { request in
            switch request {
            case .mailSources: return Self.ok(.mailSourcesResult(.init(sources: sources)))
            case .accounts: return Self.ok(.accountsResult(.init(loaded: false, accounts: [])))
            default: return Self.problem(.invalidRequest)
            }
        }.transport)
        let unfiltered = try await unreadRegistry.calendarAccounts()
        XCTAssertEqual(unfiltered.map(\.accountID), ["acc2_n", "acc_old_node", "acc2_a", "acc_old_gmail_com"])
    }

    /// A window the core hasn't read (no coverage: never fetched, or dropped from its cache) is partial, so its empty
    /// answer never replaces what the week shows; a read one is complete (P7-seed).
    func testAWindowTheCoreHasntReadIsPartial() async throws {
        let script = Script { request in
            switch request {
            case .calendarWindow(let read):
                let fetched = read.window.start.hasPrefix("2026-11-01")
                return Self.ok(.calendarWindowResult(.init(events: [], accounts: [
                    .init(accountID: "acc_a", route: .node, stale: !fetched, coverage: fetched ? "complete" : nil)])))
            default:
                return Self.problem(.invalidRequest)
            }
        }
        let account = await CoreCalendarService(transport: script.transport).merged(accountIDs: ["acc_a"])
        let unread = try await account.timedWindow(.init(window: .init(start: "2026-12-01T00:00:00Z", end: "2026-12-08T00:00:00Z", timezone: "UTC"), cursor: "", refresh: false))
        XCTAssertEqual(unread.snapshot.coverage, "partial")
        let read = try await account.timedWindow(.init(window: .init(start: "2026-11-01T00:00:00Z", end: "2026-11-08T00:00:00Z", timezone: "UTC"), cursor: "", refresh: false))
        XCTAssertEqual(read.snapshot.coverage, "complete")
    }

    /// The merged calendar reads every account at once (refresh subscribes them for the window), hands the core's
    /// instants through, and sends a command to the account that owns its connection.
    func testTheMergedCalendarReadsAllAndRoutesCommands() async throws {
        let connectionB = CoreAPIV1.CalendarWireConnection(
            id: "conn2", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "b@example.com", delivery: .google, enabled: true,
            calendars: [.init(id: "cal2", name: "B", color: "#00aa00", timezone: "UTC", writable: true, scheduling: false, meet: true)])
        let script = Script { request in
            switch request {
            case .calendarRefresh(let refresh):
                XCTAssertEqual(refresh.accountIDs, ["acc_a", "acc_b"])
                XCTAssertEqual(refresh.subscribe, true, "a shown window is subscribed")
                return Self.ok(.calendarRefreshResult(.init(accounts: [.init(accountID: "acc_a", route: .node, stale: false), .init(accountID: "acc_b", route: .direct, stale: false)])))
            case .calendarWindow(let read):
                XCTAssertEqual(read.accountIDs, ["acc_a", "acc_b"])
                var other = Self.wireEvent("e2")
                other.connectionID = "conn2"
                other.calendarID = "cal2"
                return Self.ok(.calendarWindowResult(.init(
                    events: [.init(accountID: "acc_a", color: "#3366ff", startInstant: 1_000, endInstant: 2_000, event: Self.wireEvent("e1")),
                             .init(accountID: "acc_b", color: "#00aa00", startInstant: 0, endInstant: 86_400_000, startDay: "2026-11-12", endDay: "2026-11-13", event: other)],
                    accounts: [.init(accountID: "acc_a", route: .node, stale: false, coverage: "complete"),
                               .init(accountID: "acc_b", route: .direct, stale: true, coverage: "partial")])))
            case .calendarConnections(let read):
                XCTAssertEqual(read.accountIDs, ["acc_a", "acc_b"])
                return Self.ok(.calendarConnectionsResult(.init(accounts: [
                    .init(accountID: "acc_a", route: .node, connections: [Self.wireConnection]),
                    .init(accountID: "acc_b", route: .direct, connections: [connectionB])])))
            case .calendarCommand(let command):
                return Self.ok(.calendarCommandResult(.init(receipt: Self.wireReceipt(command.command.operationID, .pending))))
            case .calendarReceipts(let read):
                return Self.ok(.calendarReceiptsResult(.init(receipts: read.operationIDs.map { Self.wireReceipt($0) }, unknownOperationIDs: [], abandonedOperationIDs: [])))
            default:
                return Self.problem(.invalidRequest)
            }
        }
        let service = CoreCalendarService(transport: script.transport)
        let merged = await service.merged(accountIDs: ["acc_a", "acc_b"])
        XCTAssertEqual(merged.accountID, "acc_a")
        let window = try await merged.timedWindow(.init(window: Self.window, cursor: "", refresh: true))
        XCTAssertEqual(window.snapshot.events.map(\.id), ["e1", "e2"])
        XCTAssertEqual(window.times, [.init(startInstant: 1_000, endInstant: 2_000), .init(startInstant: 0, endInstant: 86_400_000, startDay: "2026-11-12", endDay: "2026-11-13")])
        XCTAssertEqual(window.snapshot.coverage, "partial", "one account's window isn't whole")
        let connections = try await merged.connections()
        XCTAssertEqual(connections.map(\.id), ["conn1", "conn2"])

        let create = NodeCalendarCommand(
            operationID: "op-b", connectionID: "conn2", generation: 1, eventID: "", invitationID: "", revision: "", scope: .occurrence,
            create: .init(calendarID: "cal2", title: "B", location: "", notes: "",
                          start: .init(kind: .date, value: "2027-01-01", timezone: "UTC"), end: .init(kind: .date, value: "2027-01-02", timezone: "UTC"),
                          repeat: .none, guests: [], conference: .none))
        _ = try await merged.submit(create)
        _ = try await merged.receipts(operationIDs: ["op-b", "op-other"])
        let routed = script.recorded.compactMap { request -> String? in
            switch request {
            case .calendarCommand(let command): "command:\(command.accountID)"
            case .calendarReceipts(let read): "receipts:\(read.accountID):\(read.operationIDs.joined(separator: ","))"
            default: nil
            }
        }
        XCTAssertEqual(routed, ["command:acc_b", "receipts:acc_b:op-b", "receipts:acc_a:op-other"])

        await merged.invalidate()
        do {
            _ = try await merged.connections()
            XCTFail("an invalidated merged calendar answered")
        } catch is CancellationError {}
    }

    /// P7-u1 review: after a rebuild (a relaunch, or the account that sent an operation removed so another became the
    /// first), an operation this merged calendar didn't send is read from every account until one knows it, never
    /// only the first; it is unknown only when every account says so, and one an account holds without a receipt yet
    /// is not unknown.
    func testAReceiptIsReadFromWhicheverAccountKnowsIt() async throws {
        let script = Script { request in
            guard case .calendarReceipts(let read) = request else { return Self.problem(.invalidRequest) }
            let known: Set<String> = read.accountID == "acc_old" ? ["op-old"] : ["op-new"]
            let held: Set<String> = read.accountID == "acc_old" ? ["op-held"] : []
            return Self.ok(.calendarReceiptsResult(.init(
                receipts: read.operationIDs.filter(known.contains).map { Self.wireReceipt($0) },
                unknownOperationIDs: read.operationIDs.filter { !known.contains($0) && !held.contains($0) }, abandonedOperationIDs: [])))
        }
        let service = CoreCalendarService(transport: script.transport)
        let merged = await service.merged(accountIDs: ["acc_new", "acc_old"])
        let receipts = try await merged.receipts(operationIDs: ["op-old", "op-new", "op-held"])
        XCTAssertEqual(receipts.map(\.operationID), ["op-old", "op-new"])
        // The account that answered is remembered: the next read goes straight there.
        let before = script.recorded.count
        _ = try await merged.receipts(operationIDs: ["op-old"])
        guard case .calendarReceipts(let read) = script.recorded[before] else { return XCTFail("no read") }
        XCTAssertEqual(read.accountID, "acc_old")
        XCTAssertEqual(script.recorded.count, before + 1)
        do {
            _ = try await merged.receipts(operationIDs: ["op-old", "op-nowhere"])
            XCTFail("an operation no account knows answered")
        } catch NodeCalendarError.unknownOperation {}
    }

    /// P7-u1: an operation the core gave up on (`abandonedOperationIDs`) is final and uncertain: a read of it throws
    /// `deliveryUncertain` (after publishing its last receipt), from one account and through a merged calendar, and is
    /// never asked of another account.
    func testAnAbandonedOperationReadsAsFinalUncertain() async throws {
        let script = Script { request in
            guard case .calendarReceipts(let read) = request else { return Self.problem(.invalidRequest) }
            guard read.accountID == "acc_a" else { return Self.problem(.invalidRequest) }
            return Self.ok(.calendarReceiptsResult(.init(
                receipts: read.operationIDs.filter { $0 != "op-silent" }.map { Self.wireReceipt($0, .pending) },
                unknownOperationIDs: [],
                abandonedOperationIDs: read.operationIDs.filter { $0 != "op-fine" })))
        }
        let service = CoreCalendarService(transport: script.transport)
        let account = await service.account("acc_a")
        var updates = await account.receiptUpdates().makeAsyncIterator()
        do {
            _ = try await account.receipts(operationIDs: ["op-gone"])
            XCTFail("an abandoned operation read as still on its way")
        } catch NodeCalendarError.deliveryUncertain {}
        let last = await updates.next()
        XCTAssertEqual(last?.operationID, "op-gone")
        XCTAssertEqual(last?.calendar, .pending)
        let fine = try await account.receipts(operationIDs: ["op-fine"])
        XCTAssertEqual(fine.map(\.operationID), ["op-fine"])

        let merged = await service.merged(accountIDs: ["acc_a", "acc_b"])
        do {
            _ = try await merged.receipts(operationIDs: ["op-silent"])
            XCTFail("an abandoned operation without a receipt read as held")
        } catch NodeCalendarError.deliveryUncertain {}
        let snapshot = try await merged.receiptSnapshot(operationIDs: ["op-gone", "op-silent"])
        XCTAssertEqual(snapshot.receipts.map(\.operationID), ["op-gone"])
        XCTAssertEqual(Set(snapshot.abandoned), ["op-gone", "op-silent"])
        let asked = script.recorded.compactMap { request -> String? in
            if case .calendarReceipts(let read) = request { return read.accountID }
            return nil
        }
        XCTAssertFalse(asked.contains("acc_b"), "a given-up operation was asked of another account")
    }

    func testASecondResponseTapFollowsTheCanonicalReceipt() async throws {
        let script = Script { request in
            switch request {
            case .calendarCommand:
                return Self.ok(.calendarCommandResult(.init(receipt: Self.wireReceipt("earlier-tap", .pending))))
            case .calendarReceipts:
                return Self.ok(.calendarReceiptsResult(.init(receipts: [Self.wireReceipt("earlier-tap")], unknownOperationIDs: [], abandonedOperationIDs: [])))
            default: return Self.problem(.invalidRequest)
            }
        }
        let service = CoreCalendarService(transport: script.transport)
        let account = await service.account("acc")
        let command = NodeCalendarCommand(operationID: "after-relaunch", connectionID: "conn1", generation: 1,
            eventID: "e1", invitationID: "invite", revision: "r1", scope: .occurrence, response: .accepted)
        let admitted = try await account.submit(command)
        XCTAssertEqual(admitted.operationID, "after-relaunch")
        let receipts = try await account.receipts(operationIDs: ["after-relaunch"])
        XCTAssertEqual(receipts.first?.operationID, "after-relaunch")
        XCTAssertEqual(receipts.first?.calendar, .confirmed)
    }

    private static func kind(_ request: CoreAPIV1.Request) -> String {
        guard let data = try? JSONEncoder().encode(request),
              let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return "" }
        return object["kind"] as? String ?? ""
    }
}
