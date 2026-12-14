import Foundation
import PlainpostNodeTransport
import PlainpostProtocolTypes

// The device-wide calendar seam over the core (phase 7 plan, decision 4; P7-b1). One `CoreCalendarService` serves every
// account: `account(_:)` hands out the per-account `CalendarServing` the UI already speaks (commands, reads), and
// `mergedWindow(…)` answers the merged week across accounts. Whether an account is Direct or Node is the core's
// routing, never this file's: every request names its account and the core picks the engine.
//
// What the Swift Node client's authority did (deleted in P7-d), this keeps for the core: `invalidate()`, generation
// fencing of in-flight answers, one call at a time per account (an actor), receipts published once to every
// surface (`receiptUpdates()`, now also fed by the core's `calendarChanged{scope: receipts}`), and the sending
// mailboxes (the Node's mailbox assignments for a Node account, the account's own identities for a Direct one).
//
// This target never links the bridge (A8: PlainpostUI and the libraries below it depend on it). The core is reached
// through `CoreCalendarTransport`, two closures over core-api-v1 envelopes: the host builds it from the bridge
// (`PlainpostCore.calendarCall`/`calendarSubmit`, PlainpostCore+Calendar.swift) or, in the Mac app, calls from its
// reader core and submits over the service's core-submit XPC. The core's `calendarChanged` events reach the service
// through `coreEvent(_:)`, wired by the host to the one consumer of the core's event stream.

/// How the service reaches the core: a call (a bounded local read, either role) and a submit (the writer's).
/// Each answers the core's response envelope as it came, so a refusal keeps its `calendarProblem` or `calendarBusy`.
/// A thrown error is the transport's own (the core closed, XPC down).
public struct CoreCalendarTransport: Sendable {
    public var call: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope
    public var submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope

    public init(
        call: @escaping @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope,
        submit: @escaping @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope
    ) {
        self.call = call
        self.submit = submit
    }
}

/// Where an account's calendar sending mailboxes come from (decision 4): a Node account's are the Node's "drafts"
/// mailbox assignments (`DeviceAccountModel.sendingMailboxChoices`), a Direct account's its address and send-as
/// identities. The host supplies both; an answer it can't get is empty, never an error.
public struct CoreCalendarSendingMailboxSource: Sendable {
    public var node: @Sendable (_ accountID: String) async -> [CalendarSendingMailbox]
    public var direct: @Sendable (_ accountID: String) async -> [CalendarSendingMailbox]

    public init(
        node: @escaping @Sendable (_ accountID: String) async -> [CalendarSendingMailbox],
        direct: @escaping @Sendable (_ accountID: String) async -> [CalendarSendingMailbox]
    ) {
        self.node = node
        self.direct = direct
    }

    public static let none = CoreCalendarSendingMailboxSource(node: { _ in [] }, direct: { _ in [] })
}

/// A refusal the core answered for a calendar request, in the core's own terms (the merged reads and the
/// service-level requests throw it; `CoreCalendarAccount` maps it to `NodeCalendarError` for `CalendarServing`).
public enum CoreCalendarFailure: Error, Equatable, Sendable {
    /// `calendar_failed`: node-calendar-v1's problem category and code.
    case calendar(CoreAPIV1.CalendarWireProblem)
    /// `calendar_busy` (ResetStore's calendar half): steps still in flight.
    case busy(steps: Int)
    /// Any other core error (`invalid_request`, `forbidden`, `closed`, …).
    case core(code: String, message: String)
    /// The core answered a result of another kind.
    case unexpectedResult
}

/// One `calendarChanged` the core announced (decision 5): re-read `scope` of `accountID`.
public struct CoreCalendarChange: Equatable, Sendable {
    public var accountID: String
    public var scope: CoreAPIV1.CalendarChangedScope
    public var operationIDs: [String]

    public init(accountID: String, scope: CoreAPIV1.CalendarChangedScope, operationIDs: [String] = []) {
        self.accountID = accountID
        self.scope = scope
        self.operationIDs = operationIDs
    }
}

/// One event of the merged week: the account and the calendar's colour, the instants the core resolved
/// (Unix milliseconds) and, for an all-day event, its days.
public struct CoreCalendarWindowEvent: Equatable, Sendable {
    public var accountID: String
    public var color: String
    public var startInstant: Int
    public var endInstant: Int
    public var startDay: String?
    public var endDay: String?
    public var event: NodeCalendarEvent

    public init(accountID: String, color: String, startInstant: Int, endInstant: Int, startDay: String? = nil, endDay: String? = nil, event: NodeCalendarEvent) {
        self.accountID = accountID
        self.color = color
        self.startInstant = startInstant
        self.endInstant = endInstant
        self.startDay = startDay
        self.endDay = endDay
        self.event = event
    }
}

/// One account's part of a merged answer: its route, whether what it shows is stale, and its problem if its route
/// failed (the other accounts still answer).
public struct CoreCalendarAccountState: Equatable, Sendable {
    public var accountID: String
    public var route: CoreAPIV1.CalendarRoute
    public var stale: Bool
    public var refreshedAt: String?
    public var coverage: String?
    public var problem: CoreAPIV1.CalendarWireProblem?

    public init(accountID: String, route: CoreAPIV1.CalendarRoute, stale: Bool, refreshedAt: String? = nil, coverage: String? = nil, problem: CoreAPIV1.CalendarWireProblem? = nil) {
        self.accountID = accountID
        self.route = route
        self.stale = stale
        self.refreshedAt = refreshedAt
        self.coverage = coverage
        self.problem = problem
    }
}

/// The merged week (`CalendarWindow`): every account's events in the core's order, and each account's state.
public struct CoreCalendarMergedWindow: Equatable, Sendable {
    public var events: [CoreCalendarWindowEvent]
    public var accounts: [CoreCalendarAccountState]

    public init(events: [CoreCalendarWindowEvent], accounts: [CoreCalendarAccountState]) {
        self.events = events
        self.accounts = accounts
    }
}

/// One account's connections in a merged `CalendarConnections` answer.
public struct CoreCalendarAccountConnections: Equatable, Sendable {
    public var accountID: String
    public var route: CoreAPIV1.CalendarRoute
    public var connections: [NodeCalendarConnection]
    public var problem: CoreAPIV1.CalendarWireProblem?

    public init(accountID: String, route: CoreAPIV1.CalendarRoute, connections: [NodeCalendarConnection], problem: CoreAPIV1.CalendarWireProblem? = nil) {
        self.accountID = accountID
        self.route = route
        self.connections = connections
        self.problem = problem
    }
}

/// `CalendarAccess`: which route the account's calendar takes and whether it can be used.
public struct CoreCalendarAccess: Equatable, Sendable {
    public var accountID: String
    public var route: CoreAPIV1.CalendarRoute
    public var state: CoreAPIV1.CalendarAccessState
    public var grantedScopes: [String]
    /// The device calendar file's state (R7): a reset's carry-over still pending, a carry-over given up on, deleted
    /// accounts a kept file still holds. The device's, on every route's answer; nil when there is nothing to report.
    public var store: CoreAPIV1.CalendarStoreState?

    public init(
        accountID: String, route: CoreAPIV1.CalendarRoute, state: CoreAPIV1.CalendarAccessState, grantedScopes: [String] = [],
        store: CoreAPIV1.CalendarStoreState? = nil
    ) {
        self.accountID = accountID
        self.route = route
        self.state = state
        self.grantedScopes = grantedScopes
        self.store = store
    }
}

/// One mail account's calendar route, as the merged calendar orders them (P7-u2).
public struct CoreCalendarAccountRoute: Equatable, Hashable, Sendable {
    public var accountID: String
    public var route: CoreAPIV1.CalendarRoute

    public init(accountID: String, route: CoreAPIV1.CalendarRoute) {
        self.accountID = accountID
        self.route = route
    }

    /// `MailSources` rows (account, source) in the merged calendar's order: `node_backed` first (node and fallback: the
    /// calendar stays the Node's), then `direct`, each by account ID. Any other source has no calendar.
    public static func ordered(_ sources: [(accountID: String, source: String)]) -> [CoreCalendarAccountRoute] {
        let node = Set(sources.filter { $0.source == "node_backed" }.map(\.accountID)).sorted()
        let direct = Set(sources.filter { $0.source == "direct" }.map(\.accountID)).subtracting(node).sorted()
        return node.map { .init(accountID: $0, route: .node) } + direct.map { .init(accountID: $0, route: .direct) }
    }
}

/// The device-wide calendar: one per core (per app process), shared by every surface.
public actor CoreCalendarService {
    nonisolated let transport: CoreCalendarTransport
    nonisolated let mailboxSource: CoreCalendarSendingMailboxSource
    private var accounts: [String: CoreCalendarAccount] = [:]
    private var generation: UInt64 = 0
    private var changeObservers: [UUID: (accounts: Set<String>?, continuation: AsyncStream<CoreCalendarChange>.Continuation)] = [:]
    /// The core's events in the order they came: one consumer, so `changes()` never reorders them (P7-b1 review).
    private nonisolated let events: AsyncStream<CoreAPIV1.CoreEvent>.Continuation

    public init(transport: CoreCalendarTransport, sendingMailboxes: CoreCalendarSendingMailboxSource = .none) {
        self.transport = transport
        self.mailboxSource = sendingMailboxes
        let (stream, continuation) = AsyncStream<CoreAPIV1.CoreEvent>.makeStream(bufferingPolicy: .bufferingNewest(1_024))
        events = continuation
        Task { [weak self] in
            for await event in stream {
                guard let self else { return }
                switch event {
                case .storeReset: await self.invalidate()
                case .calendarChanged(let changed): await self.calendarChanged(changed)
                default: break
                }
            }
        }
    }

    deinit { events.finish() }

    // MARK: Accounts

    /// The account's calendar: the same instance for every surface until it is invalidated, then a new one.
    public func account(_ accountID: String) async -> CoreCalendarAccount {
        if let existing = accounts[accountID] {
            // `isValid` suspends: meanwhile `invalidate()` can drop this instance, or another caller can replace it.
            let valid = await existing.isValid
            if let current = accounts[accountID] {
                if current !== existing { return current }
                if valid { return existing }
            }
        }
        let account = CoreCalendarAccount(accountID: accountID, transport: transport, mailboxSource: mailboxSource) { [weak self] in
            await self?.changes(accountIDs: [accountID]) ?? AsyncStream { $0.finish() }
        }
        accounts[accountID] = account
        return account
    }

    /// The merged calendar over `accountIDs` (decision 4; at least one): the week's window across them, commands sent
    /// to the account that owns the connection. Its first account is the one new connections and unknown operations
    /// go to.
    public func merged(accountIDs: [String]) -> CoreMergedCalendar {
        precondition(!accountIDs.isEmpty, "a merged calendar needs an account")
        return CoreMergedCalendar(service: self, accountIDs: accountIDs)
    }

    /// The Node-backed mail accounts, by account ID (the core's `MailSources`): the order in which the core picks the
    /// account that represents a Node's one calendar, so the first is the Node's calendar account (P7-u1).
    public func nodeAccountIDs() async throws -> [String] {
        try await calendarAccounts().filter { $0.route == .node }.map(\.accountID)
    }

    /// Every mail account with a calendar (P7-u2, decision 1), in the merged calendar's order: the Node-backed ones by
    /// account ID (node and fallback alike: the first is the Node's representative), then the Direct ones by account ID
    /// (each its own calendar on this device). The core's `MailSources` decides the route, as its router does.
    ///
    /// Only the registry's accounts (the core's `Accounts`, which leaves out those being deleted) have a calendar, as
    /// only they are served (`DeviceMailScope`): a source row can outlive its account (an `acc_` account older builds
    /// left when it came back under its `acc2_` ID). Listed, such an account showed as a nameless Direct calendar
    /// account, with any calendar rows it left (two Google connections, no calendar) that the core never repairs, since
    /// it refuses an account it doesn't know. A registry that can't be read (not loaded yet) filters nothing.
    public func calendarAccounts() async throws -> [CoreCalendarAccountRoute] {
        let result = try await CoreCalendarValues.answer(transport.call(.mailSources(.init())))
        guard case .mailSourcesResult(let answer) = result else { throw CoreCalendarFailure.unexpectedResult }
        var sources = answer.sources
        if let registered = await registeredAccountIDs() {
            sources = sources.filter { registered.contains($0.accountID) }
        }
        return CoreCalendarAccountRoute.ordered(sources.map { ($0.accountID, $0.source) })
    }

    /// The registry's account IDs; nil when it can't be read.
    private func registeredAccountIDs() async -> Set<String>? {
        guard let result = try? await CoreCalendarValues.answer(transport.call(.accounts(.init()))),
              case .accountsResult(let answer) = result, answer.loaded else { return nil }
        return Set(answer.accounts.map(\.accountID))
    }

    /// The merged calendar over every account with a calendar (`calendarAccounts()`); nil with none.
    public func mergedOverAllAccounts() async throws -> CoreMergedCalendar? {
        let accounts = try await calendarAccounts()
        guard !accounts.isEmpty else { return nil }
        return merged(accounts: accounts)
    }

    /// `merged(accountIDs:)` that knows which of its accounts are Direct.
    public func merged(accounts: [CoreCalendarAccountRoute]) -> CoreMergedCalendar {
        precondition(!accounts.isEmpty, "a merged calendar needs an account")
        return CoreMergedCalendar(service: self, accountIDs: accounts.map(\.accountID),
                                  directAccountIDs: Set(accounts.filter { $0.route == .direct }.map(\.accountID)))
    }

    /// Ends every account's calendar (the store was reset, the device left its account): answers in flight are
    /// dropped (`CancellationError`), receipt streams finish, and `account(_:)` hands out new instances. The change
    /// streams stay open, so the views keep listening.
    public func invalidate() async {
        generation &+= 1
        let ended = Array(accounts.values)
        accounts = [:]
        for account in ended { await account.invalidate() }
    }

    /// Ends one account's calendar (the account was removed or switched its source).
    public func invalidate(accountID: String) async {
        guard let account = accounts.removeValue(forKey: accountID) else { return }
        await account.invalidate()
    }

    /// The sending mailboxes the account's calendar may use (re-read each time; empty when unknown).
    public func sendingMailboxes(accountID: String) async -> [CalendarSendingMailbox] {
        await account(accountID).sendingMailboxes()
    }

    // MARK: Events

    /// The host forwards every core event here; only `calendarChanged` matters to the calendar.
    public nonisolated func coreEvent(_ event: CoreAPIV1.CoreEvent) {
        switch event {
        case .calendarChanged, .storeReset: events.yield(event)
        default: break
        }
    }

    /// One `calendarChanged` (coalesced by the core, ≤ 1 per 250 ms per account and scope): the change streams get
    /// it, and a receipts change re-reads the named operations so `receiptUpdates()` publishes them (it replaces the
    /// receipt polls).
    public func calendarChanged(_ changed: CoreAPIV1.CalendarChanged) async {
        let change = CoreCalendarChange(accountID: changed.accountID, scope: changed.scope, operationIDs: changed.operationIDs ?? [])
        for observer in changeObservers.values where observer.accounts?.contains(change.accountID) ?? true { observer.continuation.yield(change) }
        guard change.scope == .receipts, !change.operationIDs.isEmpty, let account = accounts[change.accountID] else { return }
        await account.follow(operationIDs: change.operationIDs)
    }

    /// Every `calendarChanged` from now on (the week re-queries on `window`, Settings on `connections` and `access`,
    /// the thread cards on `invitations`).
    public func changes() -> AsyncStream<CoreCalendarChange> { changes(accountIDs: nil) }

    /// `changes()` for `accountIDs` only (nil: every account).
    public func changes(accountIDs: Set<String>?) -> AsyncStream<CoreCalendarChange> {
        let (stream, continuation) = AsyncStream<CoreCalendarChange>.makeStream(bufferingPolicy: .bufferingNewest(256))
        let id = UUID()
        changeObservers[id] = (accountIDs, continuation)
        continuation.onTermination = { [weak self] _ in Task { await self?.removeChangeObserver(id) } }
        return stream
    }

    private func removeChangeObserver(_ id: UUID) { changeObservers[id] = nil }

    // MARK: Merged reads and refresh

    /// `CalendarWindow`: one merged, ordered window over `accountIDs` (1…16). `hidden` names calendars the week
    /// doesn't show. An answer that arrives after `invalidate()` is dropped.
    public func mergedWindow(
        accountIDs: [String], window: NodeCalendarWindow, hidden: [(accountID: String, calendarID: String)] = [], showDeclined: Bool
    ) async throws -> CoreCalendarMergedWindow {
        let request = CoreAPIV1.CalendarWindow(
            accountIDs: accountIDs, window: CoreCalendarValues.wire(window),
            hidden: hidden.isEmpty ? nil : hidden.map { CoreAPIV1.CalendarRef(accountID: $0.accountID, calendarID: $0.calendarID) },
            showDeclined: showDeclined)
        let result = try await fencedService { try await CoreCalendarValues.answer(transport.call(.calendarWindow(request))) }
        guard case .calendarWindowResult(let answer) = result else { throw CoreCalendarFailure.unexpectedResult }
        return try CoreCalendarValues.mergedWindow(answer)
    }

    /// `CalendarConnections` over several accounts, merged in request order.
    public func connections(accountIDs: [String]) async throws -> [CoreCalendarAccountConnections] {
        let result = try await fencedService { try await CoreCalendarValues.answer(transport.call(.calendarConnections(.init(accountIDs: accountIDs)))) }
        guard case .calendarConnectionsResult(let answer) = result else { throw CoreCalendarFailure.unexpectedResult }
        return try answer.accounts.map {
            CoreCalendarAccountConnections(accountID: $0.accountID, route: $0.route, connections: try $0.connections.map(CoreCalendarValues.connection), problem: $0.problem)
        }
    }

    /// `CalendarRefresh` (a submit): refreshes the accounts' calendars, for `window` first when given; `subscribe`
    /// keeps a Node account's calendar refreshing for the next five minutes. Each account answers its own state.
    @discardableResult
    public func refresh(accountIDs: [String], window: NodeCalendarWindow? = nil, subscribe: Bool = false) async throws -> [CoreCalendarAccountState] {
        let request = CoreAPIV1.CalendarRefresh(accountIDs: accountIDs, window: window.map(CoreCalendarValues.wire), subscribe: subscribe ? true : nil)
        let result = try await fencedService { try await CoreCalendarValues.answer(transport.submit(.calendarRefresh(request))) }
        guard case .calendarRefreshResult(let answer) = result else { throw CoreCalendarFailure.unexpectedResult }
        return answer.accounts.map(CoreCalendarValues.state)
    }

    /// `CalendarAccess`: the account's route and whether its calendar can be used.
    public func access(accountID: String) async throws -> CoreCalendarAccess {
        try await CoreCalendarValues.access(transport, accountID: accountID)
    }

    /// A Node's Google client ID (nil when the Node has no Google client): the Node account move's and Sign In
    /// Again's Google sign-in reads it through the writer core on both apps (P7-d), so the code it gets is one that
    /// Node can redeem (#76: every membership's Node, not the first's):
    /// - `accountID`: the Node that serves that Node-backed account (`CalendarCapabilities{accountID}`; Sign In Again);
    /// - else the paired Node of the membership whose Node account is `nodeAccountID` (`CalendarCapabilities{pairedNode,
    ///   nodeAccountID}`; a move to the membership the page shows), nil: the device's first Node's.
    /// `submit` is the writer core's, answering its result or throwing its error.
    public static func pairedNodeGoogleClientID(
        nodeAccountID: String? = nil, accountID: String? = nil,
        submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    ) async throws -> String? {
        let request: CoreAPIV1.CalendarCapabilities = if let accountID {
            .init(accountID: accountID)
        } else {
            .init(pairedNode: true, nodeAccountID: nodeAccountID.flatMap { $0.isEmpty ? nil : $0 })
        }
        let result = try await submit(.calendarCapabilities(request))
        guard case .calendarCapabilitiesResult(let answer) = result else { throw CoreCalendarFailure.unexpectedResult }
        return try CoreCalendarValues.capabilities(answer).google.clientID
    }

    /// `pairedNodeGoogleClientID(nodeAccountID:accountID:submit:)` over a submit that answers the core's envelope
    /// (`PlainpostCore.calendarSubmit`).
    public static func pairedNodeGoogleClientID(
        nodeAccountID: String? = nil, accountID: String? = nil,
        envelope submit: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope
    ) async throws -> String? {
        try await pairedNodeGoogleClientID(nodeAccountID: nodeAccountID, accountID: accountID) { try CoreCalendarValues.answer(await submit($0)) }
    }

    private func fencedService<T: Sendable>(_ action: @Sendable () async throws -> T) async throws -> T {
        let started = generation
        let result = try await action()
        try Task.checkCancellation()
        guard generation == started else { throw CancellationError() }
        return result
    }
}

/// One account's calendar over the core: the `CalendarServing` the UI speaks. Calls run one at a time; an answer
/// that arrives after `invalidate()` (or after a newer generation started) is dropped with `CancellationError`. An
/// invalidated account is never used again: `CoreCalendarService.account(_:)` hands out a new one.
public actor CoreCalendarAccount: AccountCalendar {
    public nonisolated let accountID: String
    private nonisolated let transport: CoreCalendarTransport
    private nonisolated let mailboxSource: CoreCalendarSendingMailboxSource
    private var generation: UInt64 = 0
    private var valid = true
    private var busy = false
    private var waiters: [CheckedContinuation<Void, Never>] = []
    private var observers: [UUID: AsyncStream<NodeCalendarReceipt>.Continuation] = [:]
    private var observedReceipts: [String: NodeCalendarReceipt] = [:]
    private var operationAliases: [String: String] = [:]
    /// Messages already handed to the writer's ingest (`forwardIngest`).
    private var ingestForwarded: Set<String> = []
    private nonisolated let changes: @Sendable () async -> AsyncStream<CoreCalendarChange>

    init(
        accountID: String, transport: CoreCalendarTransport, mailboxSource: CoreCalendarSendingMailboxSource,
        changes: @escaping @Sendable () async -> AsyncStream<CoreCalendarChange> = { AsyncStream { $0.finish() } }
    ) {
        self.accountID = accountID
        self.transport = transport
        self.mailboxSource = mailboxSource
        self.changes = changes
    }

    var isValid: Bool { valid }

    /// The core's `calendarChanged` for this account.
    public func calendarChanges() async -> AsyncStream<CoreCalendarChange> {
        guard valid else { return AsyncStream { $0.finish() } }
        return await changes()
    }

    public func currentSendingMailboxes() async -> [CalendarSendingMailbox] { await sendingMailboxes() }

    public func accountID(ofConnection connectionID: String) async -> String { accountID }

    public func calendarAccess(accountID owner: String) async throws -> CoreCalendarAccess? {
        guard owner == accountID else { return nil }
        guard valid else { throw CancellationError() }
        return try await CoreCalendarValues.access(transport, accountID: owner)
    }

    /// Decision 12's import: `CalendarFollowOperation`. True when the core knew the operation already; it is durably
    /// the core's once this returns.
    public func followOperation(_ command: NodeCalendarCommand, operation: CalendarFollowedOperation) async throws -> Bool {
        let wire = try CoreCalendarValues.serving { try CoreCalendarValues.command(command) }
        let request = CoreAPIV1.CalendarFollowOperation(
            accountID: accountID, operationID: command.operationID, operation: operation == .create ? .create : .response, command: wire)
        let result = try await fenced { try await $0.submit(.calendarFollowOperation(request)) }
        guard case .calendarFollowOperationResult(let answer) = result, answer.operationID == command.operationID else {
            throw NodeCalendarError.invalidResponse
        }
        return answer.known
    }

    public func invalidate() {
        valid = false
        generation &+= 1
        let finished = observers.values
        observers = [:]
        observedReceipts = [:]
        finished.forEach { $0.finish() }
    }

    /// Thread cards and the week share one receipt truth: every changed durable receipt read, admitted, or announced
    /// by the core (`calendarChanged{scope: receipts}`) for this account is published once. (`async` so a call on the
    /// concrete type picks this, not `CalendarServing`'s empty default.)
    public func receiptUpdates() async -> AsyncStream<NodeCalendarReceipt> {
        let (stream, continuation) = AsyncStream<NodeCalendarReceipt>.makeStream(bufferingPolicy: .bufferingNewest(64))
        guard valid else { continuation.finish(); return stream }
        let id = UUID()
        observers[id] = continuation
        continuation.onTermination = { [weak self] _ in Task { await self?.removeObserver(id) } }
        return stream
    }

    /// The account's sending mailboxes for its route (re-read each time; empty when the route or the list is
    /// unknown).
    public func sendingMailboxes() async -> [CalendarSendingMailbox] {
        guard valid, let access = try? await CoreCalendarValues.access(transport, accountID: accountID) else { return [] }
        switch access.route {
        case .node: return await mailboxSource.node(accountID)
        case .direct: return await mailboxSource.direct(accountID)
        }
    }

    // MARK: CalendarServing

    public func capabilities() async throws -> NodeCalendarCapabilities {
        let result = try await fenced(capability: true) { [accountID] in
            try await $0.submit(.calendarCapabilities(.init(accountID: accountID)))
        }
        guard case .calendarCapabilitiesResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        let capabilities = try CoreCalendarValues.serving { try CoreCalendarValues.capabilities(answer) }
        guard capabilities.version == 1 else { throw NodeCalendarError.unsupported }
        return capabilities
    }

    public func connections() async throws -> [NodeCalendarConnection] {
        let result = try await fenced { [accountID] in try await $0.call(.calendarConnections(.init(accountIDs: [accountID]))) }
        guard case .calendarConnectionsResult(let answer) = result,
              answer.accounts.count == 1, let mine = answer.accounts.first, mine.accountID == accountID else { throw NodeCalendarError.invalidResponse }
        if let problem = mine.problem { throw CoreCalendarValues.servingError(problem) }
        return try CoreCalendarValues.serving { try mine.connections.map(CoreCalendarValues.connection) }
    }

    /// A Node account sends the Node's connection command as it is; a Direct account configures its own CalDAV
    /// server, or Google on its own calendar grant (SPEC-H 8.1: a new one from the consent's code, or the one it holds).
    public func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult {
        let accountID = accountID
        let route = RouteBox()
        let result: CoreAPIV1.Result
        do {
            result = try await fenced { transport in
                let access = try await CoreCalendarValues.access(transport, accountID: accountID)
                route.value = access.route
                let configure = try CoreCalendarValues.configure(command, accountID: accountID, route: access.route)
                return try await transport.submit(.calendarConfigure(configure))
            }
        } catch NodeCalendarError.unavailable where route.value == .node {
            // The core answers a lost Node answer as unavailable, like a send that never left: the setup may be under
            // way on the Node, so Settings says "Finishing setup…" and reads the connections again (P7-n1 review).
            throw NodeCalendarError.deliveryUncertain
        }
        guard case .calendarConnectionResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        return try CoreCalendarValues.serving { try CoreCalendarValues.connectionResult(answer) }
    }

    public func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult {
        let request = CoreAPIV1.CalendarDisconnect(
            accountID: accountID, operationID: command.operationID, connectionID: command.connectionID,
            expectedGeneration: try CoreCalendarValues.counter(command.expectedGeneration))
        let result = try await fenced { try await $0.submit(.calendarDisconnect(request)) }
        guard case .calendarConnectionResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        return try CoreCalendarValues.serving { try CoreCalendarValues.connectionResult(answer) }
    }

    /// The account's window, whole: the core pages the Node's window itself, so there is never a next cursor. A first
    /// read with `refresh` refreshes the account's calendar for the window first (`CalendarRefresh`), as the Node's
    /// window-request did. Declined events are included; the week filters them.
    public func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        try await timedWindow(request).snapshot
    }

    /// `window` with the instants the core resolved (decision 11). A read with `refresh` subscribes the account's
    /// calendar for the window (`CalendarRefresh{subscribe}`, P7-n1): the core refreshes it every 5 minutes while the
    /// week renews it.
    public func timedWindow(_ request: NodeCalendarWindowRequest) async throws -> CalendarTimedWindow {
        // This service never hands out a cursor; one from elsewhere restarts from the first page.
        guard request.cursor.isEmpty else { throw NodeCalendarError.snapshotChanged }
        let accountID = accountID
        let window = CoreCalendarValues.wire(request.window)
        let result = try await fenced { transport in
            if request.refresh {
                _ = try await transport.submit(.calendarRefresh(.init(accountIDs: [accountID], window: window, subscribe: true)))
            }
            return try await transport.call(.calendarWindow(.init(accountIDs: [accountID], window: window, showDeclined: true)))
        }
        guard case .calendarWindowResult(let answer) = result,
              answer.accounts.count == 1, let state = answer.accounts.first, state.accountID == accountID,
              answer.events.allSatisfy({ $0.accountID == accountID }) else { throw NodeCalendarError.invalidResponse }
        if let problem = state.problem { throw CoreCalendarValues.servingError(problem) }
        let events = try CoreCalendarValues.serving { try answer.events.map { try CoreCalendarValues.event($0.event) } }
        return CalendarTimedWindow(
            snapshot: NodeCalendarWindowSnapshot(
                events: events, window: request.window, coverage: CoreCalendarValues.coverage([state]),
                refreshedAt: state.refreshedAt ?? "", failures: [:], nextCursor: ""),
            times: answer.events.map(CoreCalendarValues.times))
    }

    public func event(id: String) async throws -> NodeCalendarEvent {
        let result = try await fenced { [accountID] in try await $0.call(.calendarEvent(.init(accountID: accountID, eventID: id))) }
        guard case .calendarEventResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        return try CoreCalendarValues.serving { try CoreCalendarValues.event(answer.event) }
    }

    public func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] {
        let result = try await fenced { [accountID] in try await $0.call(.calendarInvitations(.init(accountID: accountID, messageIDs: messageIDs))) }
        guard case .calendarInvitationsResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        forwardIngest(answer.ingestPending ?? [])
        return try CoreCalendarValues.serving { try answer.invitations.map(CoreCalendarValues.invitation) }
    }

    /// The Mac's reader core can only peek at a Direct account's mail (P7-i1): what a full read would still do (an
    /// old message's discovery, a leaf to fetch or ingest) comes back as `ingestPending`, and goes to the writer once
    /// (`CalendarIngest`, a submit nobody waits on, P7-u3). The writer's loop does it and says
    /// `calendarChanged{invitations}`, and the card reads again. Accepted messages go once per account handle; a
    /// refused submit or lost reply is retried on the next read. The
    /// writer's discovery markers bound what it repeats anyway. The iPhone's writer core answers none.
    private func forwardIngest(_ pending: [String]) {
        let fresh = pending.filter { !ingestForwarded.contains($0) }
        guard !fresh.isEmpty, valid else { return }
        if ingestForwarded.count > 4_096 { ingestForwarded = [] }
        ingestForwarded.formUnion(fresh)
        let transport = transport, accountID = accountID
        Task.detached(priority: .utility) {
            for start in stride(from: 0, to: fresh.count, by: 200) {
                let batch = Array(fresh[start..<min(fresh.count, start + 200)])
                do {
                    let response = try await transport.submit(.calendarIngest(.init(accountID: accountID, messageIDs: batch)))
                    if !response.ok { await self.retryIngest(batch) }
                } catch {
                    // A lost reply is safe to retry: the writer uses discovery markers and idempotent ingest.
                    await self.retryIngest(batch)
                }
            }
        }
    }

    private func retryIngest(_ ids: [String]) {
        ingestForwarded.subtract(ids)
    }

    /// A refusal the core answers as unavailable reads the same for a send that never left and for one whose answer
    /// was lost or unreadable (P7-n1: the Node route keeps such an operation and follows it). So the operation is
    /// read back: admitted → its receipt; unknown → it never reached the core (`unavailable`, the form may resend the
    /// same operation); in neither list (or no answer) → it may have arrived (`deliveryUncertain`): a resave must
    /// keep its operation ID, never make a second event.
    public func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        let wire = try CoreCalendarValues.serving { try CoreCalendarValues.command(command) }
        let result: CoreAPIV1.Result
        do {
            result = try await fenced { [accountID] in try await $0.submit(.calendarCommand(.init(accountID: accountID, command: wire))) }
        } catch NodeCalendarError.unavailable {
            return try await afterUnavailableSubmit(command.operationID)
        }
        guard case .calendarCommandResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        var receipt = try CoreCalendarValues.serving { try CoreCalendarValues.receipt(answer.receipt) }
        if receipt.operationID != command.operationID {
            guard command.response != nil || command.edit != nil else { throw NodeCalendarError.invalidResponse }
            operationAliases[command.operationID] = receipt.operationID
            receipt.operationID = command.operationID
        }
        publish([receipt])
        return receipt
    }

    private func afterUnavailableSubmit(_ operationID: String) async throws -> NodeCalendarReceipt {
        let read: ([NodeCalendarReceipt], [String], [String])
        do {
            read = try await readReceipts([operationID])
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw NodeCalendarError.deliveryUncertain
        }
        if let receipt = read.0.first(where: { $0.operationID == operationID }) {
            publish([receipt])
            return receipt
        }
        throw read.1.contains(operationID) ? NodeCalendarError.unavailable : NodeCalendarError.deliveryUncertain
    }

    /// Throws `unknownOperation` when the core reports any requested operation as never admitted for this account, and
    /// otherwise `deliveryUncertain` when it stopped checking any (`abandonedOperationIDs`, P7-u1): that outcome is
    /// final, it may have applied, and the operation is never sent again. Receipts read are published first.
    public func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        let (receipts, unknown, abandoned) = try await receiptsAndUnknown(operationIDs: operationIDs)
        guard unknown.isEmpty else { throw NodeCalendarError.unknownOperation }
        guard abandoned.isEmpty else { throw NodeCalendarError.deliveryUncertain }
        return receipts
    }

    public func receiptSnapshot(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], abandoned: [String]) {
        let (receipts, unknown, abandoned) = try await receiptsAndUnknown(operationIDs: operationIDs)
        guard unknown.isEmpty else { throw NodeCalendarError.unknownOperation }
        return (receipts, abandoned)
    }

    /// The receipts read (and published), the operations the core reported unknown for this account (so a merged
    /// calendar can ask another account for those), and those it gave up on.
    func receiptsAndUnknown(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], unknown: [String], abandoned: [String]) {
        let (receipts, unknown, abandoned) = try await readReceipts(operationIDs)
        publish(receipts)
        return (receipts, unknown, abandoned)
    }

    /// Re-reads operations the core announced (`calendarChanged{scope: receipts}`) and publishes their receipts;
    /// unknown ones and failures are left to the next read.
    func follow(operationIDs: [String]) async {
        let unique = Array(NSOrderedSet(array: operationIDs)) as? [String] ?? operationIDs
        var start = 0
        while start < unique.count, valid {
            let end = min(start + CoreAPIV1.calendarReceiptsOperationIDsMaxItems, unique.count)
            if let (receipts, _, _) = try? await readReceipts(Array(unique[start..<end])) { publish(receipts) }
            start = end
        }
    }

    private func readReceipts(_ operationIDs: [String]) async throws -> ([NodeCalendarReceipt], [String], [String]) {
        let result = try await fenced { [accountID] in try await $0.call(.calendarReceipts(.init(accountID: accountID, operationIDs: operationIDs))) }
        guard case .calendarReceiptsResult(let answer) = result else { throw NodeCalendarError.invalidResponse }
        let requested = Set(operationIDs)
        guard Set(answer.unknownOperationIDs).count == answer.unknownOperationIDs.count,
              answer.unknownOperationIDs.allSatisfy(requested.contains),
              Set(answer.abandonedOperationIDs).count == answer.abandonedOperationIDs.count,
              answer.abandonedOperationIDs.allSatisfy({ requested.contains($0) && !answer.unknownOperationIDs.contains($0) }),
              answer.receipts.allSatisfy({ receipt in requested.contains(receipt.operationID) || requested.contains(where: { operationAliases[$0] == receipt.operationID }) }),
              answer.receipts.count + answer.unknownOperationIDs.count <= operationIDs.count else { throw NodeCalendarError.invalidResponse }
        let normalized = operationIDs.compactMap { id -> CoreAPIV1.CalendarWireReceipt? in
            guard var receipt = answer.receipts.first(where: { $0.operationID == id || $0.operationID == operationAliases[id] }) else { return nil }
            receipt.operationID = id
            return receipt
        }
        let receipts = try CoreCalendarValues.serving { try normalized.map(CoreCalendarValues.receipt) }
        return (receipts, answer.unknownOperationIDs, answer.abandonedOperationIDs)
    }

    private func removeObserver(_ id: UUID) { observers[id] = nil }

    private func publish(_ receipts: [NodeCalendarReceipt]) {
        guard valid else { return }
        for receipt in receipts where observedReceipts[receipt.operationID] != receipt {
            if observedReceipts.count >= 1_024 { observedReceipts = [:] }
            observedReceipts[receipt.operationID] = receipt
            observers.values.forEach { $0.yield(receipt) }
        }
    }

    /// One request at a time for this account, fenced by the generation it started in. The core's refusal is
    /// mapped to `NodeCalendarError` (`capability`: the capabilities read, where "not found" means unsupported).
    private func fenced(
        capability: Bool = false, _ action: @Sendable (CoreCalendarEnvelopes) async throws -> CoreAPIV1.Result
    ) async throws -> CoreAPIV1.Result {
        let started = generation
        guard valid else { throw CancellationError() }
        if busy { await withCheckedContinuation { waiters.append($0) } } else { busy = true }
        defer {
            if waiters.isEmpty { busy = false } else { waiters.removeFirst().resume() }
        }
        try Task.checkCancellation()
        guard valid, generation == started else { throw CancellationError() }
        let result: CoreAPIV1.Result
        do {
            result = try await action(CoreCalendarEnvelopes(transport: transport))
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            throw CoreCalendarValues.servingError(error, capability: capability)
        }
        try Task.checkCancellation()
        guard valid, generation == started else { throw CancellationError() }
        return result
    }
}

/// The transport with each envelope opened: a result, or the core's refusal as `CoreCalendarFailure`.
struct CoreCalendarEnvelopes: Sendable {
    let transport: CoreCalendarTransport

    func call(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        try CoreCalendarValues.answer(await transport.call(request))
    }

    func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        try CoreCalendarValues.answer(await transport.submit(request))
    }
}

/// The generated core-api-v1 calendar shapes (node-calendar-v1's, copied into core-api's `$defs`) ↔ the
/// `NodeCalendar*` values the views use. A value the generated type can carry but the wire can't (a negative
/// counter, a command response of `none`) is refused here.
enum CoreCalendarValues {
    static func answer(_ envelope: CoreAPIV1.ResponseEnvelope) throws -> CoreAPIV1.Result {
        if envelope.ok, let result = envelope.result { return result }
        guard let error = envelope.error else { throw CoreCalendarFailure.unexpectedResult }
        if let problem = error.calendarProblem { throw CoreCalendarFailure.calendar(problem) }
        if let busy = error.calendarBusy { throw CoreCalendarFailure.busy(steps: busy.steps) }
        throw CoreCalendarFailure.core(code: error.code.rawValue, message: error.message)
    }

    static func access(_ transport: CoreCalendarTransport, accountID: String) async throws -> CoreCalendarAccess {
        try await access(CoreCalendarEnvelopes(transport: transport), accountID: accountID)
    }

    static func access(_ transport: CoreCalendarEnvelopes, accountID: String) async throws -> CoreCalendarAccess {
        let result = try await transport.call(.calendarAccess(.init(accountID: accountID)))
        guard case .calendarAccessResult(let answer) = result, answer.accountID == accountID else { throw CoreCalendarFailure.unexpectedResult }
        return CoreCalendarAccess(accountID: answer.accountID, route: answer.route, state: answer.state, grantedScopes: answer.grantedScopes ?? [], store: answer.store)
    }

    // MARK: Errors

    /// Runs a value mapping; a value the views can't hold is the Node client's `invalidResponse`.
    static func serving<T>(_ map: () throws -> T) throws -> T {
        do { return try map() } catch let error as NodeCalendarError { throw error } catch { throw NodeCalendarError.invalidResponse }
    }

    /// The core's refusal in the Node client's terms, so the views keep their copy: the problem codes refine a
    /// conflict as the Node's 409 bodies did; `not_found` is the Node's 404 (unsupported for capabilities, else an
    /// answer the client can't use); a core that is closed or busy is unavailable.
    static func servingError(_ error: any Error, capability: Bool = false) -> any Error {
        switch error {
        case let error as NodeCalendarError: return error
        case CoreCalendarFailure.calendar(let problem): return servingError(problem, capability: capability)
        case CoreCalendarFailure.core(let code, _) where code == CoreAPIV1.CoreErrorCode.invalidRequest.rawValue: return NodeCalendarError.invalidResponse
        // The core's `forbidden` is the Node's 403 (P7-b1 review): authorization, not an outage.
        case CoreCalendarFailure.core(let code, _) where code == CoreAPIV1.CoreErrorCode.forbidden.rawValue: return NodeCalendarError.unauthorized
        case CoreCalendarFailure.unexpectedResult: return NodeCalendarError.invalidResponse
        default: return NodeCalendarError.unavailable
        }
    }

    static func servingError(_ problem: CoreAPIV1.CalendarWireProblem, capability: Bool = false) -> NodeCalendarError {
        switch problem.category {
        case .invalidRequest: return .invalidResponse
        case .unauthorized: return .unauthorized
        case .notFound: return capability ? .unsupported : .invalidResponse
        case .unavailable: return .unavailable
        case .conflict:
            switch problem.code {
            case .targetCalendarRequired: return .targetCalendarRequired
            case .snapshotChanged: return .snapshotChanged
            case .calendarIndexPending: return .calendarIndexPending
            case nil: return .conflict
            }
        }
    }

    // MARK: Generated → NodeCalendar*

    static func unsigned(_ value: Int) throws -> UInt64 {
        guard value >= 0 else { throw NodeCalendarError.invalidResponse }
        return UInt64(value)
    }

    static func counter(_ value: UInt64) throws -> Int {
        guard value <= UInt64(Int.max) else { throw NodeCalendarError.invalidResponse }
        return Int(value)
    }

    static func time(_ time: CoreAPIV1.CalendarWireEventTime) -> NodeCalendarTime {
        NodeCalendarTime(kind: time.kind == .date ? .date : .dateTime, value: time.value, timezone: time.timezone)
    }

    static func participation(_ response: CoreAPIV1.CalendarWireResponse?) -> NodeCalendarParticipation {
        switch response {
        case nil: .none
        case .needsAction: .needsAction
        case .accepted: .accepted
        case .tentative: .tentative
        case .declined: .declined
        }
    }

    static func event(_ event: CoreAPIV1.CalendarWireEvent) throws -> NodeCalendarEvent {
        NodeCalendarEvent(
            id: event.id, connectionID: event.connectionID, calendarID: event.calendarID, recurrenceID: event.recurrenceID,
            organizer: event.organizer, revision: event.revision, sequence: try unsigned(event.sequence), stamp: event.stamp,
            title: event.title, location: event.location, notes: event.notes, start: time(event.start), end: time(event.end),
            recurring: event.recurring, cancelled: event.cancelled, attendeeAddress: event.attendeeAddress,
            response: participation(event.response), canEditOccurrence: event.canEditOccurrence, canEditSeries: event.canEditSeries,
            canRespond: event.canRespond, disabledReason: event.disabledReason, threadID: event.threadID, messageID: event.messageID,
            providerLink: event.providerLink, conferenceURL: event.conferenceURL)
    }

    static func provider(_ provider: CoreAPIV1.CalendarWireProvider) -> NodeCalendarProviderKind {
        switch provider {
        case .google: .google
        case .caldav: .caldav
        }
    }

    static func owner(_ delivery: CoreAPIV1.CalendarWireDelivery) -> NodeCalendarDeliveryOwner {
        switch delivery {
        case .google: .google
        case .caldavServer: .caldavServer
        case .email: .email
        }
    }

    static func step(_ state: CoreAPIV1.CalendarWireStepState) -> NodeCalendarStepState {
        switch state {
        case .notNeeded: .notNeeded
        case .pending: .pending
        case .inFlight: .inFlight
        case .confirmed: .confirmed
        case .failed: .failed
        case .uncertain: .uncertain
        }
    }

    static func connection(_ connection: CoreAPIV1.CalendarWireConnection) throws -> NodeCalendarConnection {
        NodeCalendarConnection(
            id: connection.id, generation: try unsigned(connection.generation), kind: provider(connection.kind),
            sendingMailbox: connection.sendingMailbox, attendeeAddress: connection.attendeeAddress,
            delivery: owner(connection.delivery), enabled: connection.enabled,
            calendars: connection.calendars.map {
                NodeCalendarCollection(id: $0.id, name: $0.name, color: $0.color, timezone: $0.timezone, writable: $0.writable, scheduling: $0.scheduling, meet: $0.meet)
            })
    }

    static func connectionResult(_ result: CoreAPIV1.CalendarConnectionResult) throws -> NodeCalendarConnectionResult {
        let code: NodeCalendarConnectionCode = if let value = result.code {
            try NodeCalendarConnectionCode(rawValue: value.rawValue).unwrap()
        } else { .none }
        return NodeCalendarConnectionResult(connection: try connection(result.connection), operationID: result.operationID, state: step(result.state), code: code, approvalOrigin: result.approvalOrigin)
    }

    static func receipt(_ receipt: CoreAPIV1.CalendarWireReceipt) throws -> NodeCalendarReceipt {
        NodeCalendarReceipt(
            operationID: receipt.operationID, owner: owner(receipt.owner), calendar: step(receipt.calendar),
            delivery: step(receipt.delivery), code: receipt.code, eventID: receipt.eventID, revision: receipt.revision)
    }

    static func invitation(_ invitation: CoreAPIV1.CalendarWireInvitation) throws -> NodeCalendarInvitation {
        let state: NodeCalendarInvitationState = switch invitation.state {
        case .actionable: .actionable
        case .superseded: .superseded
        case .cancelled: .cancelled
        case .unresolved: .unresolved
        case .informational: .informational
        }
        return NodeCalendarInvitation(
            id: invitation.id, eventID: invitation.eventID, messageID: invitation.messageID, uid: invitation.uid,
            organizer: invitation.organizer, attendeeAddress: invitation.attendeeAddress, recurrenceID: invitation.recurrenceID,
            method: invitation.method, revision: invitation.revision, state: state, sequence: try unsigned(invitation.sequence),
            stamp: invitation.stamp, title: invitation.title, location: invitation.location,
            start: invitation.start.map(time), end: invitation.end.map(time), meetingURL: invitation.meetingURL,
            calendarEventID: invitation.calendarEventID)
    }

    static func capabilities(_ result: CoreAPIV1.CalendarCapabilitiesResult) throws -> NodeCalendarCapabilities {
        guard result.google.configured == (result.google.clientID != nil) else { throw NodeCalendarError.invalidResponse }
        return NodeCalendarCapabilities(
            version: try unsigned(result.version), providers: result.providers.map(provider), enabled: result.enabled,
            google: NodeCalendarGoogleAvailability(clientID: result.google.clientID))
    }

    static func times(_ event: CoreAPIV1.CalendarWindowEvent) -> CalendarWindowEventTimes? {
        CalendarWindowEventTimes(startInstant: event.startInstant, endInstant: event.endInstant, startDay: event.startDay, endDay: event.endDay)
    }

    /// The snapshot's coverage: "complete" when every account's window is whole, as the Node's was. Stale isn't
    /// partial: a stale window holds every event it knew, and the week keeps nothing a whole one dropped. A window the
    /// core hasn't read yet (no coverage: never fetched, or dropped from its cache) is partial: its empty answer
    /// mustn't wipe what the week shows (P7-seed: the agenda's first page vanished once its window left the cache).
    static func coverage(_ states: [CoreAPIV1.CalendarAccountState]) -> String {
        states.allSatisfy({ $0.coverage == "complete" }) ? "complete" : "partial"
    }

    static func state(_ state: CoreAPIV1.CalendarAccountState) -> CoreCalendarAccountState {
        CoreCalendarAccountState(
            accountID: state.accountID, route: state.route, stale: state.stale, refreshedAt: state.refreshedAt,
            coverage: state.coverage, problem: state.problem)
    }

    static func mergedWindow(_ result: CoreAPIV1.CalendarWindowResult) throws -> CoreCalendarMergedWindow {
        CoreCalendarMergedWindow(
            events: try result.events.map {
                CoreCalendarWindowEvent(
                    accountID: $0.accountID, color: $0.color, startInstant: $0.startInstant, endInstant: $0.endInstant,
                    startDay: $0.startDay, endDay: $0.endDay, event: try event($0.event))
            },
            accounts: result.accounts.map(state))
    }

    // MARK: NodeCalendar* → generated

    static func wire(_ window: NodeCalendarWindow) -> CoreAPIV1.CalendarWireWindow {
        CoreAPIV1.CalendarWireWindow(start: window.start, end: window.end, timezone: window.timezone)
    }

    static func timeKind(_ kind: NodeCalendarTimeKind) -> CoreAPIV1.CalendarWireTimeKind {
        kind == .date ? .date : .dateTime
    }

    static func wireProvider(_ kind: NodeCalendarProviderKind) -> CoreAPIV1.CalendarWireProvider {
        kind == .google ? .google : .caldav
    }

    static func command(_ command: NodeCalendarCommand) throws -> CoreAPIV1.CalendarWireCommand {
        let response: CoreAPIV1.CalendarWireResponse? = switch command.response {
        case nil: nil
        case .some(.none): throw NodeCalendarError.invalidResponse
        case .some(.needsAction): .needsAction
        case .some(.accepted): .accepted
        case .some(.tentative): .tentative
        case .some(.declined): .declined
        }
        return CoreAPIV1.CalendarWireCommand(
            operationID: command.operationID, connectionID: command.connectionID, generation: try counter(command.generation),
            eventID: command.eventID, invitationID: command.invitationID, revision: command.revision,
            scope: command.scope == .series ? .series : .occurrence,
            edit: command.edit.map {
                CoreAPIV1.CalendarWireEdit(
                    title: $0.title, location: $0.location, notes: $0.notes,
                    start: .init(kind: timeKind($0.start.kind), value: $0.start.value, timezone: $0.start.timezone),
                    end: .init(kind: timeKind($0.end.kind), value: $0.end.value, timezone: $0.end.timezone))
            },
            response: response,
            create: command.create.map(create),
            targetCalendarID: command.targetCalendarID)
    }

    static func create(_ create: NodeCalendarCreate) -> CoreAPIV1.CalendarWireCreate {
        CoreAPIV1.CalendarWireCreate(
            calendarID: create.calendarID, title: create.title, location: create.location, notes: create.notes,
            start: .init(kind: timeKind(create.start.kind), value: create.start.value, timezone: create.start.timezone),
            end: .init(kind: timeKind(create.end.kind), value: create.end.value, timezone: create.end.timezone),
            repeat: CoreAPIV1.CalendarWireRepeat(rawValue: create.repeat.rawValue) ?? .none,
            guests: create.guests,
            conference: create.conference == .googleMeet ? .googleMeet : .none)
    }

    /// The UI's connection command on the account's route: the Node takes it as it is; a Direct account takes its
    /// CalDAV server (never the mail password: the command carries the calendar's own) or Google: with the
    /// calendar-only consent's code, a new calendar grant the core redeems and keeps (`googleGrant`, SPEC-H 8.1);
    /// without one, the calendar grant the account already holds (`googleExistingGrant`). The client ID is the
    /// core's own registered one.
    static func configure(_ command: NodeCalendarConnectionCommand, accountID: String, route: CoreAPIV1.CalendarRoute) throws -> CoreAPIV1.CalendarConfigure {
        let expected = try counter(command.expectedGeneration)
        switch route {
        case .node:
            let configuration = CoreAPIV1.CalendarWireConfiguration(
                google: command.configuration.google.map {
                    .init(authorizationCode: $0.authorizationCode, codeVerifier: $0.codeVerifier, clientID: $0.clientID, redirectURI: $0.redirectURI)
                },
                caldav: command.configuration.caldav.map(caldav))
            let wire = CoreAPIV1.CalendarWireConnectionCommand(
                operationID: command.operationID, connectionID: command.connectionID, expectedGeneration: expected,
                kind: wireProvider(command.kind), configuration: configuration,
                sendingMailboxID: command.sendingMailboxID, attendeeAddress: command.attendeeAddress)
            return .init(accountID: accountID, command: .node(.init(command: wire)))
        case .direct:
            switch command.kind {
            case .caldav:
                guard let caldav = command.configuration.caldav else { throw NodeCalendarError.invalidResponse }
                return .init(accountID: accountID, command: .caldav(.init(
                    operationID: command.operationID, connectionID: command.connectionID, expectedGeneration: expected,
                    caldav: Self.caldav(caldav))))
            case .google:
                if let google = command.configuration.google {
                    return .init(accountID: accountID, command: .googleGrant(.init(
                        operationID: command.operationID, connectionID: command.connectionID, expectedGeneration: expected,
                        authorization: .init(
                            authorizationCode: google.authorizationCode, codeVerifier: google.codeVerifier,
                            redirectURI: google.redirectURI))))
                }
                return .init(accountID: accountID, command: .googleExistingGrant(.init(
                    operationID: command.operationID, connectionID: command.connectionID, expectedGeneration: expected)))
            }
        }
    }

    static func caldav(_ caldav: NodeCalendarCalDAVConfiguration) -> CoreAPIV1.CalendarWireCalDAVConfiguration {
        .init(endpoint: caldav.endpoint, username: caldav.username, password: caldav.password, approvedRedirectOrigins: caldav.approvedRedirectOrigins)
    }
}

/// The route a fenced configure found, for its error mapping.
private final class RouteBox: @unchecked Sendable {
    private let lock = NSLock()
    private var stored: CoreAPIV1.CalendarRoute?
    var value: CoreAPIV1.CalendarRoute? {
        get { lock.withLock { stored } }
        set { lock.withLock { stored = newValue } }
    }
}

private extension Optional {
    func unwrap() throws -> Wrapped {
        guard let self else { throw NodeCalendarError.invalidResponse }
        return self
    }
}
