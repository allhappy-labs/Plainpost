import Foundation
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// The device's calendar accounts seen as one calendar (phase 7 plan, decision 4; P7-u1): what the week, the event
/// form, Settings and the thread cards hold. Reads are merged across the accounts (`CalendarWindow`,
/// `CalendarConnections` and `CalendarRefresh` over all of them, in their order); a command goes to the account that
/// owns its connection, a receipt read to the account its operation was sent through, then to the others (`receipts`).
/// The first account takes what names no account (a new connection, an invitation it didn't show).
///
/// Several mail accounts on one Node share its one calendar: the core answers it once, through the account that
/// represents the Node (`nodeAccountIDs()`'s first), so the merged week never shows an event twice.
///
/// It never holds an account's instance: each request asks the service, so a store reset's `invalidate()` heals on
/// the next request. Invalidating the merged calendar itself (the device left its account) ends it for good.
public actor CoreMergedCalendar: AccountCalendar {
    public nonisolated let accountID: String
    public nonisolated let accountIDs: [String]
    /// The accounts whose calendar is this device's own (Direct, P7-u2); the others are on the Node.
    public nonisolated let directAccountIDs: Set<String>
    private let service: CoreCalendarService
    private var valid = true
    private var connectionAccounts: [String: String] = [:]
    private var operationAccounts: [String: String] = [:]
    private var eventAccounts: [String: String] = [:]
    private var messageAccounts: [String: String] = [:]
    /// The last capabilities read: the week asks on every load, and a Node's answer changes rarely.
    private var capabilitiesRead: (value: NodeCalendarCapabilities, at: Date)?
    private static let capabilitiesKept: TimeInterval = 600

    init(service: CoreCalendarService, accountIDs: [String], directAccountIDs: Set<String> = []) {
        self.service = service
        self.accountIDs = accountIDs
        self.directAccountIDs = directAccountIDs.intersection(accountIDs)
        self.accountID = accountIDs[0]
    }

    public nonisolated var calendarAccountIDs: [String] { accountIDs }

    /// Operations a ledger knows the account of (the effects sweep after a relaunch): their receipts are read there
    /// first. An account this calendar doesn't cover, or an operation it already placed, is left as it is.
    public func rememberOperations(_ operationIDs: [String], accountID: String) async {
        guard accountIDs.contains(accountID) else { return }
        for id in operationIDs where operationAccounts[id] == nil { operationAccounts[id] = accountID }
    }

    /// A new connection for `accountID` (Settings' per-account setup, P7-u2): a Direct account's own CalDAV server.
    public func configure(_ command: NodeCalendarConnectionCommand, accountID owner: String) async throws -> NodeCalendarConnectionResult {
        guard accountIDs.contains(owner) else { throw NodeCalendarError.invalidResponse }
        let result = try await account(owner).configure(command)
        connectionAccounts[result.connection.id] = owner
        capabilitiesRead = nil
        return result
    }

    /// `CalendarAccess` for one of the covered accounts.
    public func calendarAccess(accountID owner: String) async throws -> CoreCalendarAccess? {
        guard valid else { throw CancellationError() }
        guard accountIDs.contains(owner) else { return nil }
        return try await service.access(accountID: owner)
    }

    public func invalidate() async {
        valid = false
        for id in accountIDs { await service.invalidate(accountID: id) }
    }

    private func account(_ id: String? = nil) async throws -> CoreCalendarAccount {
        guard valid else { throw CancellationError() }
        return await service.account(id ?? accountID)
    }

    private func remember(_ ids: [String], in map: inout [String: String], account: String) {
        if map.count > 4_096 { map = [:] }
        for id in ids { map[id] = account }
    }

    // MARK: AccountCalendar

    public func accountID(ofConnection connectionID: String) async -> String { connectionAccounts[connectionID] ?? accountID }

    public func currentSendingMailboxes() async -> [CalendarSendingMailbox] {
        guard valid else { return [] }
        return await service.sendingMailboxes(accountID: accountID)
    }

    public func calendarChanges() async -> AsyncStream<CoreCalendarChange> {
        guard valid else { return AsyncStream { $0.finish() } }
        return await service.changes(accountIDs: Set(accountIDs))
    }

    public func followOperation(_ command: NodeCalendarCommand, operation: CalendarFollowedOperation) async throws -> Bool {
        let owner = connectionAccounts[command.connectionID] ?? accountID
        let known = try await account(owner).followOperation(command, operation: operation)
        operationAccounts[command.operationID] = owner
        return known
    }

    /// Every account's receipts, published once (each account's own stream).
    public func receiptUpdates() async -> AsyncStream<NodeCalendarReceipt> {
        let (stream, continuation) = AsyncStream<NodeCalendarReceipt>.makeStream(bufferingPolicy: .bufferingNewest(64))
        guard valid else { continuation.finish(); return stream }
        var sources: [AsyncStream<NodeCalendarReceipt>] = []
        for id in accountIDs { sources.append(await service.account(id).receiptUpdates()) }
        let task = Task {
            await withTaskGroup(of: Void.self) { group in
                for source in sources {
                    group.addTask { for await receipt in source { continuation.yield(receipt) } }
                }
            }
            continuation.finish()
        }
        continuation.onTermination = { _ in task.cancel() }
        return stream
    }

    // MARK: CalendarServing

    public func capabilities() async throws -> NodeCalendarCapabilities {
        if let read = capabilitiesRead, Date().timeIntervalSince(read.at) < Self.capabilitiesKept { return read.value }
        let capabilities = try await account().capabilities()
        guard valid else { throw CancellationError() }
        capabilitiesRead = (capabilities, Date())
        return capabilities
    }

    /// Every account's connections, in account order. An account whose route failed is left out while another
    /// answers; when none does, the first account's problem is the answer.
    public func connections() async throws -> [NodeCalendarConnection] {
        guard valid else { throw CancellationError() }
        let answers: [CoreCalendarAccountConnections]
        do {
            answers = try await service.connections(accountIDs: accountIDs)
        } catch {
            throw CoreCalendarValues.servingError(error)
        }
        guard valid else { throw CancellationError() }
        if let problem = answers.first?.problem, answers.allSatisfy({ $0.problem != nil }) { throw CoreCalendarValues.servingError(problem) }
        var merged: [NodeCalendarConnection] = []
        for answer in answers where answer.problem == nil {
            remember(answer.connections.map(\.id), in: &connectionAccounts, account: answer.accountID)
            merged += answer.connections
        }
        return merged
    }

    public func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult {
        let owner = command.connectionID.flatMap { connectionAccounts[$0] } ?? accountID
        let result = try await account(owner).configure(command)
        connectionAccounts[result.connection.id] = owner
        capabilitiesRead = nil
        return result
    }

    public func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult {
        try await account(connectionAccounts[command.connectionID]).disconnect(command)
    }

    public func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        try await timedWindow(request).snapshot
    }

    /// The merged window (`CalendarWindow` over every account), declined events included (the week filters them). A
    /// read with `refresh` first refreshes every account for the window and subscribes it (`CalendarRefresh{subscribe}`):
    /// the core keeps it fresh for 5 minutes, and each refresh renews it. An account whose route failed shows nothing
    /// while another answers, and the snapshot's `failures` names it (by account ID: `windowFailed` when its window
    /// didn't read, `refreshFailed` when only its refresh did), so the week says which calendar is missing rather than
    /// showing it as one with no events; when none answers, the first account's problem is the answer.
    public func timedWindow(_ request: NodeCalendarWindowRequest) async throws -> CalendarTimedWindow {
        guard request.cursor.isEmpty else { throw NodeCalendarError.snapshotChanged }
        guard valid else { throw CancellationError() }
        let merged: CoreCalendarMergedWindow
        var refreshes: [CoreCalendarAccountState] = []
        do {
            if request.refresh {
                refreshes = try await service.refresh(accountIDs: accountIDs, window: request.window, subscribe: true)
            }
            merged = try await service.mergedWindow(accountIDs: accountIDs, window: request.window, showDeclined: true)
        } catch {
            throw CoreCalendarValues.servingError(error)
        }
        guard valid else { throw CancellationError() }
        if let problem = merged.accounts.first?.problem, merged.accounts.allSatisfy({ $0.problem != nil }) {
            throw CoreCalendarValues.servingError(problem)
        }
        for event in merged.events {
            remember([event.event.id], in: &eventAccounts, account: event.accountID)
            if !event.event.messageID.isEmpty { remember([event.event.messageID], in: &messageAccounts, account: event.accountID) }
            remember([event.event.connectionID], in: &connectionAccounts, account: event.accountID)
        }
        let answering = merged.accounts.filter { $0.problem == nil }
        let refreshed = answering.compactMap(\.refreshedAt).min() ?? ""
        var failures: [String: String] = [:]
        for account in refreshes where account.problem != nil { failures[account.accountID] = Self.refreshFailed }
        for account in merged.accounts where account.problem != nil { failures[account.accountID] = Self.windowFailed }
        return CalendarTimedWindow(
            snapshot: NodeCalendarWindowSnapshot(
                events: merged.events.map(\.event), window: request.window,
                coverage: CoreCalendarValues.coverage(answering.map { .init(accountID: $0.accountID, route: $0.route, stale: $0.stale, coverage: $0.coverage) }),
                refreshedAt: refreshed, failures: failures, nextCursor: ""),
            times: merged.events.map {
                CalendarWindowEventTimes(startInstant: $0.startInstant, endInstant: $0.endInstant, startDay: $0.startDay, endDay: $0.endDay)
            })
    }

    /// `failures`' codes for an account: its window didn't read (none of its events show), or only its refresh failed
    /// (the device's copy of its events shows).
    static let windowFailed = "unreadable"
    static let refreshFailed = "unavailable"

    public func event(id: String) async throws -> NodeCalendarEvent {
        try await account(eventAccounts[id]).event(id: id)
    }

    /// A thread's invitations: the account that showed the message's event, else the first.
    public func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] {
        let owner = messageIDs.lazy.compactMap { self.messageAccounts[$0] }.first
        return try await invitations(messageIDs: messageIDs, owner: owner ?? accountID)
    }

    /// The invitations of one mail account's messages, read from that account's calendar (each account's invitations
    /// are its own in the core: asking another account answers nothing). A mail account this calendar doesn't cover
    /// has none; with no account named, as `invitations(messageIDs:)`.
    public func invitations(messageIDs: [String], accountID mailAccount: String?) async throws -> [NodeCalendarInvitation] {
        guard let mailAccount else { return try await invitations(messageIDs: messageIDs) }
        guard accountIDs.contains(mailAccount) else { return [] }
        return try await invitations(messageIDs: messageIDs, owner: mailAccount)
    }

    /// Reads them from `owner`, and remembers whose they are: the card's event, and later reads of its messages, go there.
    private func invitations(messageIDs: [String], owner: String) async throws -> [NodeCalendarInvitation] {
        let invitations = try await account(owner).invitations(messageIDs: messageIDs)
        remember(invitations.map(\.messageID), in: &messageAccounts, account: owner)
        remember(invitations.compactMap(\.calendarEventID), in: &eventAccounts, account: owner)
        return invitations
    }

    public func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        let owner = connectionAccounts[command.connectionID] ?? accountID
        operationAccounts[command.operationID] = owner
        return try await account(owner).submit(command)
    }

    /// Each operation is read from the account it was sent through, then (unknown there, or one this calendar didn't
    /// send: after a relaunch, or a rebuild once its account was removed or another became the Node's representative)
    /// from every other account in order until one knows it; the account that answers is remembered. `unknownOperation`
    /// when any is unknown to every account, else `deliveryUncertain` when the core gave any up, as one account's read.
    public func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        let snapshot = try await receiptSnapshot(operationIDs: operationIDs)
        guard snapshot.abandoned.isEmpty else { throw NodeCalendarError.deliveryUncertain }
        return snapshot.receipts
    }

    public func receiptSnapshot(operationIDs: [String]) async throws -> (receipts: [NodeCalendarReceipt], abandoned: [String]) {
        var found: [String: NodeCalendarReceipt] = [:]
        var held: Set<String> = []  // an account has it, its receipt not read yet
        var abandoned: Set<String> = []  // the core stopped checking it: final, outcome unknown
        var asked: [String: Set<String>] = [:]
        var remaining = operationIDs
        while !remaining.isEmpty {
            // The next account for each operation: its sender first, then the accounts in order.
            var byAccount: [String: [String]] = [:]
            var order: [String] = []
            for id in remaining {
                let tried = asked[id, default: []]
                let candidates = (operationAccounts[id].map { [$0] } ?? []) + accountIDs
                guard let next = candidates.first(where: { !tried.contains($0) }) else { continue }
                if byAccount[next] == nil { order.append(next) }
                byAccount[next, default: []].append(id)
            }
            remaining = []
            for owner in order {
                let ids = byAccount[owner] ?? []
                for id in ids { asked[id, default: []].insert(owner) }
                let answer = try await account(owner).receiptsAndUnknown(operationIDs: ids)
                guard valid else { throw CancellationError() }
                let unknown = Set(answer.unknown)
                abandoned.formUnion(answer.abandoned)
                for receipt in answer.receipts where found[receipt.operationID] == nil {
                    found[receipt.operationID] = receipt
                    operationAccounts[receipt.operationID] = owner
                }
                for id in ids where found[id] == nil {
                    if unknown.contains(id) {
                        remaining.append(id)
                    } else {
                        held.insert(id)
                        operationAccounts[id] = owner
                    }
                }
            }
        }
        if operationIDs.contains(where: { found[$0] == nil && !held.contains($0) }) { throw NodeCalendarError.unknownOperation }
        return (operationIDs.compactMap { found[$0] }, Array(abandoned))
    }
}
