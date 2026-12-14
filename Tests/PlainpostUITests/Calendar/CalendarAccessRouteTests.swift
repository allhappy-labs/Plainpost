import XCTest
@testable import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

/// Where Calendar leads (P7-u2, owner decisions 1, 5 and 6), one model for both apps: a Direct account has its own
/// calendar (Connect, then ready), a Node-backed one the Node's (in fallback too), both merge, Plainpost Sync is asked
/// for only with no account at all, and an account switched between them gets the other route's state.
@MainActor
final class CalendarAccessRouteTests: XCTestCase {
    /// A scripted core: the mail sources decide each account's route, as the core's router does.
    final class Core: @unchecked Sendable {
        private let lock = NSLock()
        private var sourceRows: [(id: String, source: String, mode: String?)]
        private var accountConnections: [String: [CoreAPIV1.CalendarWireConnection]] = [:]
        private var nodeEnabled = true
        private var log: [CoreAPIV1.Request] = []

        init(_ sources: [(id: String, source: String, mode: String?)]) { sourceRows = sources }

        var requests: [CoreAPIV1.Request] { lock.withLock { log } }
        func setSources(_ sources: [(id: String, source: String, mode: String?)]) { lock.withLock { sourceRows = sources } }
        func setConnections(_ connections: [CoreAPIV1.CalendarWireConnection], for account: String) { lock.withLock { accountConnections[account] = connections } }
        func setNodeEnabled(_ enabled: Bool) { lock.withLock { nodeEnabled = enabled } }

        private func route(_ account: String) -> CoreAPIV1.CalendarRoute {
            sourceRows.first { $0.id == account }?.source == "node_backed" ? .node : .direct
        }

        func answer(_ request: CoreAPIV1.Request) -> CoreAPIV1.ResponseEnvelope {
            lock.withLock {
                log.append(request)
                switch request {
                case .mailSources:
                    return .init(ok: true, result: .mailSourcesResult(.init(sources: sourceRows.map {
                        .init(accountID: $0.id, source: $0.source, mode: $0.mode, generation: 1)
                    })))
                case .calendarAccess(let read):
                    let ready = accountConnections[read.accountID]?.contains { $0.enabled } == true
                    return .init(ok: true, result: .calendarAccessResult(.init(accountID: read.accountID, route: route(read.accountID), state: ready ? .ready : .connect)))
                case .calendarCapabilities(let read):
                    let node = read.accountID.map { route($0) == .node } ?? true
                    return .init(ok: true, result: .calendarCapabilitiesResult(.init(
                        enabled: node ? nodeEnabled : true, version: 1, providers: [.caldav],
                        google: node ? .init(configured: true, clientID: "node-client") : .init(configured: false))))
                case .calendarConnections(let read):
                    return .init(ok: true, result: .calendarConnectionsResult(.init(accounts: read.accountIDs.map {
                        .init(accountID: $0, route: route($0), connections: accountConnections[$0] ?? [])
                    })))
                case .calendarConfigure(let configure):
                    let connection = Self.connection(id: "conn-\(configure.accountID)", calendar: "work")
                    accountConnections[configure.accountID, default: []].append(connection)
                    let operation: String = switch configure.command {
                    case .caldav(let caldav): caldav.operationID
                    case .node(let node): node.command.operationID
                    case .googleExistingGrant(let google): google.operationID
                    case .googleGrant(let google): google.operationID
                    }
                    return .init(ok: true, result: .calendarConnectionResult(.init(operationID: operation, connection: connection, state: .confirmed)))
                default:
                    return .init(ok: false, error: .init(code: .invalidRequest, message: "not scripted"))
                }
            }
        }

        static func connection(id: String, calendar: String, writable: Bool = true) -> CoreAPIV1.CalendarWireConnection {
            .init(id: id, generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "me@example.com", delivery: .email, enabled: true,
                  calendars: [.init(id: calendar, name: "Work", color: "#3366ff", timezone: "UTC", writable: writable, scheduling: false, meet: false)])
        }
    }

    private func service(_ core: Core) -> CoreCalendarService {
        CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
    }

    /// What every entry point resolves: the availability and connections read through the shared read, then the route.
    private func route(_ authority: (any AccountCalendar)?, isMember: Bool = false) async -> CalendarAccessRoute {
        guard let authority else { return CalendarAccessRoute.resolve(authority: nil, isMember: isMember, availability: .unknown, connections: nil) }
        let read = await CalendarAvailability.read(authority, cache: nil, previous: nil)
        return CalendarAccessRoute.resolve(authority: authority, isMember: isMember, availability: read.availability, connections: read.connections)
    }

    func testTheMergedOrderIsTheNodesAccountsThenTheDirectOnes() {
        let ordered = CoreCalendarAccountRoute.ordered([
            ("d2", "direct"), ("n2", "node_backed"), ("d1", "direct"), ("n1", "node_backed"), ("x", "unknown"),
        ])
        XCTAssertEqual(ordered, [
            .init(accountID: "n1", route: .node), .init(accountID: "n2", route: .node),
            .init(accountID: "d1", route: .direct), .init(accountID: "d2", route: .direct),
        ])
    }

    /// A Direct account's calendar is its own: Connect, never "needs Plainpost Sync"; ready once it has a writable one.
    func testDirect() async throws {
        let core = Core([("d1", "direct", nil)])
        let calendarRead = try await service(core).mergedOverAllAccounts()
        let calendar = try XCTUnwrap(calendarRead)
        XCTAssertEqual(calendar.accountIDs, ["d1"])
        XCTAssertEqual(calendar.directAccountIDs, ["d1"])
        let connect = await route(calendar)
        XCTAssertEqual(connect, .connectCalendar)
        let copy = try XCTUnwrap(CalendarAccessCopy(route: connect, onlyDirect: CalendarAccessCopy.onlyDirect(calendar)))
        XCTAssertEqual(copy.actions, [.connect, .notNow])
        XCTAssertEqual(copy.body, CalendarAccessCopy.directConnectBody)
        XCTAssertTrue(copy.body?.contains("not your mail password") == true)
        XCTAssertFalse((copy.title + (copy.body ?? "")).contains("Plainpost Sync"))
        core.setConnections([Core.connection(id: "c1", calendar: "work")], for: "d1")
        let ready = await route(calendar)
        XCTAssertEqual(ready, .ready)
    }

    /// A Node-backed account keeps the Node's states: its calendar off on the Node replaces the week.
    func testNode() async throws {
        let core = Core([("n1", "node_backed", "node")])
        core.setConnections([Core.connection(id: "c1", calendar: "work")], for: "n1")
        let calendarRead = try await service(core).mergedOverAllAccounts()
        let calendar = try XCTUnwrap(calendarRead)
        XCTAssertEqual(calendar.directAccountIDs, [])
        let ready = await route(calendar, isMember: true)
        XCTAssertEqual(ready, .ready)
        XCTAssertFalse(CalendarAccessCopy.onlyDirect(calendar))
        core.setNodeEnabled(false)
        // The merged calendar keeps capabilities a while: a new one reads the Node's answer.
        let freshRead = try await service(core).mergedOverAllAccounts()
        let fresh = try XCTUnwrap(freshRead)
        let disabled = await route(fresh, isMember: true)
        XCTAssertEqual(disabled, .serverWithoutCalendar)
        XCTAssertTrue(disabled.replacesWeek)
    }

    /// Fallback is about the mail's reachability: the calendar stays the Node's.
    func testNodeInFallback() async throws {
        let core = Core([("n1", "node_backed", "fallback")])
        let calendarRead = try await service(core).mergedOverAllAccounts()
        let calendar = try XCTUnwrap(calendarRead)
        XCTAssertEqual(calendar.accountIDs, ["n1"])
        XCTAssertEqual(calendar.directAccountIDs, [], "a Node account in fallback isn't Direct")
        let connect = await route(calendar, isMember: true)
        XCTAssertEqual(connect, .connectCalendar)
        let copy = try XCTUnwrap(CalendarAccessCopy(route: connect, onlyDirect: CalendarAccessCopy.onlyDirect(calendar)))
        XCTAssertNotEqual(copy.body, CalendarAccessCopy.directConnectBody)
    }

    /// Both: one merged week (the Node's accounts first); a Node without Calendar no longer takes it away, and a new
    /// CalDAV calendar for the Direct account goes to that account, with no mailbox or address of the Node's.
    func testBoth() async throws {
        let core = Core([("d1", "direct", nil), ("n1", "node_backed", "node")])
        core.setNodeEnabled(false)
        let calendarRead = try await service(core).mergedOverAllAccounts()
        let calendar = try XCTUnwrap(calendarRead)
        XCTAssertEqual(calendar.accountIDs, ["n1", "d1"])
        XCTAssertEqual(calendar.directAccountIDs, ["d1"])
        XCTAssertFalse(CalendarAccessCopy.onlyDirect(calendar))
        let connect = await route(calendar, isMember: true)
        XCTAssertEqual(connect, .connectCalendar, "the Direct account's calendar is there to connect")
        let result = try await calendar.configure(.init(
            operationID: "op-1", connectionID: nil, expectedGeneration: 0, kind: .caldav,
            configuration: .init(caldav: .init(endpoint: "https://dav.example.com", username: "me", password: "calendar-pw", approvedRedirectOrigins: [])),
            sendingMailboxID: "", attendeeAddress: ""), accountID: "d1")
        XCTAssertEqual(result.state, .confirmed)
        let configures = core.requests.compactMap { if case .calendarConfigure(let c) = $0 { c } else { nil } }
        XCTAssertEqual(configures.map(\.accountID), ["d1"])
        guard case .caldav(let caldav) = configures.first?.command else { return XCTFail("a Direct CalDAV command") }
        XCTAssertEqual(caldav.caldav.password, "calendar-pw")
        let connection = await calendar.accountID(ofConnection: result.connection.id)
        XCTAssertEqual(connection, "d1")
        let ready = await route(calendar, isMember: true)
        XCTAssertEqual(ready, .ready)
    }

    /// No account with a calendar: only then does Calendar ask for Plainpost Sync (or wait for it to connect).
    func testNone() async throws {
        let core = Core([])
        let merged = try await service(core).mergedOverAllAccounts()
        XCTAssertNil(merged)
        let model = DeviceAccountModel(calendarAuthorityFactory: { try await DeviceAccountModel.coreCalendar(self.service(core)) })
        await model.prepareCalendarAuthority()
        XCTAssertNil(model.calendarAuthority)
        let outside = await route(nil)
        let member = await route(nil, isMember: true)
        XCTAssertEqual(outside, .needsSync)
        XCTAssertEqual(member, .connecting)
    }

    /// Decision 6: Node → Direct rebuilds the calendar with the account Direct (Connect: its own calendar, asked
    /// again); Direct → Node rebuilds it on the Node's.
    func testSwitched() async throws {
        let core = Core([("a1", "node_backed", "node")])
        core.setConnections([Core.connection(id: "node-conn", calendar: "work")], for: "a1")
        let service = service(core)
        let model = DeviceAccountModel(
            isNodeAccount: true, calendarAuthorityFactory: { try await DeviceAccountModel.coreCalendar(service) }, calendarService: service)
        await model.prepareCalendarAuthority()
        let onNode = try XCTUnwrap(model.calendarAuthority as? CoreMergedCalendar)
        XCTAssertEqual(onNode.directAccountIDs, [])
        let nodeRoute = await route(onNode, isMember: true)
        XCTAssertEqual(nodeRoute, .ready)

        // The switch moved the account Direct: the Direct engine has no connection for it yet.
        core.setSources([("a1", "direct", nil)])
        core.setConnections([], for: "a1")
        await model.prepareCalendarAuthority()
        let direct = try XCTUnwrap(model.calendarAuthority as? CoreMergedCalendar)
        XCTAssertFalse(direct === onNode, "a switched route builds the calendar again")
        XCTAssertEqual(direct.directAccountIDs, ["a1"])
        let directRoute = await route(direct)
        XCTAssertEqual(directRoute, .connectCalendar)

        core.setSources([("a1", "node_backed", "node")])
        core.setConnections([Core.connection(id: "node-conn", calendar: "work")], for: "a1")
        await model.prepareCalendarAuthority()
        let back = try XCTUnwrap(model.calendarAuthority as? CoreMergedCalendar)
        XCTAssertFalse(back === direct)
        XCTAssertEqual(back.directAccountIDs, [])
    }

    /// The route's own rule: a Node's states replace the week only when no account has a calendar of its own.
    func testTheNodesStatesYieldToADirectAccount() {
        let connections = [NodeCalendarConnection(
            id: "c", generation: 1, kind: .caldav, sendingMailbox: "", attendeeAddress: "", delivery: .email, enabled: true,
            calendars: [.init(id: "work", name: "Work", color: "#000000", timezone: "UTC", writable: true, scheduling: false, meet: false)])]
        for availability in [CalendarAvailability.disabled, .updateRequired] {
            XCTAssertTrue(CalendarAccessRoute.resolve(hasAuthority: true, isMember: true, availability: availability, connections: connections).replacesWeek)
            XCTAssertEqual(CalendarAccessRoute.resolve(
                hasAuthority: true, isMember: true, availability: availability, connections: connections, hasDirectAccount: true), .ready)
        }
    }
}
