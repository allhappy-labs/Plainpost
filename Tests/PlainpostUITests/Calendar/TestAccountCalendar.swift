import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// Test-only `AccountCalendar` over any `CalendarServing` (production's is `CoreCalendarAccount`): one account, calls
/// one at a time, `invalidate()` makes later and in-flight calls throw `CancellationError`, receipts from
/// `submit`/`receipts` are published to `receiptUpdates()` once per change, and tests can emit core changes
/// (`announceReceipts` as the core service handles a receipts change: announced, then read again).
actor TestAccountCalendar: AccountCalendar {
    nonisolated let accountID: String
    nonisolated let sendingMailboxes: [CalendarSendingMailbox]
    private let inner: any CalendarServing
    private var generation: UInt64 = 0
    private var valid = true
    private var busy = false
    private var waiters: [CheckedContinuation<Void, Never>] = []
    private var observers: [UUID: AsyncStream<NodeCalendarReceipt>.Continuation] = [:]
    private var observedReceipts: [String: NodeCalendarReceipt] = [:]
    private var changeObservers: [UUID: AsyncStream<CoreCalendarChange>.Continuation] = [:]

    init(_ inner: any CalendarServing, accountID: String, sendingMailboxes: [CalendarSendingMailbox] = []) {
        self.inner = inner; self.accountID = accountID; self.sendingMailboxes = sendingMailboxes
    }

    func invalidate() {
        valid = false; generation &+= 1
        let finished = observers.values; observers = [:]; observedReceipts = [:]
        finished.forEach { $0.finish() }
        let changes = changeObservers.values; changeObservers = [:]
        changes.forEach { $0.finish() }
    }

    func receiptUpdates() async -> AsyncStream<NodeCalendarReceipt> {
        let (stream, continuation) = AsyncStream<NodeCalendarReceipt>.makeStream(bufferingPolicy: .bufferingNewest(64))
        guard valid else { continuation.finish(); return stream }
        let id = UUID()
        observers[id] = continuation
        continuation.onTermination = { [weak self] _ in Task { await self?.removeObserver(id) } }
        return stream
    }

    func calendarChanges() async -> AsyncStream<CoreCalendarChange> {
        let (stream, continuation) = AsyncStream<CoreCalendarChange>.makeStream(bufferingPolicy: .bufferingNewest(64))
        guard valid else { continuation.finish(); return stream }
        let id = UUID()
        changeObservers[id] = continuation
        continuation.onTermination = { [weak self] _ in Task { await self?.removeChangeObserver(id) } }
        return stream
    }

    /// What the core's `calendarChanged` announcement is: a test emits one to every `calendarChanges()` stream.
    func emit(_ scope: CoreAPIV1.CalendarChangedScope, operationIDs: [String] = []) {
        let change = CoreCalendarChange(accountID: accountID, scope: scope, operationIDs: operationIDs)
        changeObservers.values.forEach { $0.yield(change) }
    }

    /// What `CoreCalendarService.calendarChanged` does with a receipts change: every `calendarChanges()` stream gets
    /// it, and the named operations are read again so `receiptUpdates()` publishes those that moved.
    func announceReceipts(operationIDs: [String]) async {
        emit(.receipts, operationIDs: operationIDs)
        _ = try? await receipts(operationIDs: operationIDs)
    }

    func currentSendingMailboxes() async -> [CalendarSendingMailbox] { sendingMailboxes }
    func followOperation(_ command: NodeCalendarCommand, operation: CalendarFollowedOperation) async throws -> Bool {
        throw NodeCalendarError.unsupported
    }
    func accountID(ofConnection connectionID: String) async -> String { accountID }

    func capabilities() async throws -> NodeCalendarCapabilities { try await fenced { try await $0.capabilities() } }
    func connections() async throws -> [NodeCalendarConnection] { try await fenced { try await $0.connections() } }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult {
        try await fenced { try await $0.configure(command) }
    }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult {
        try await fenced { try await $0.disconnect(command) }
    }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot {
        try await fenced { try await $0.window(request) }
    }
    func timedWindow(_ request: NodeCalendarWindowRequest) async throws -> CalendarTimedWindow {
        try await fenced { try await $0.timedWindow(request) }
    }
    func event(id: String) async throws -> NodeCalendarEvent { try await fenced { try await $0.event(id: id) } }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] {
        try await fenced { try await $0.invitations(messageIDs: messageIDs) }
    }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt {
        let receipt = try await fenced { try await $0.submit(command) }
        publish([receipt])
        return receipt
    }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] {
        let receipts = try await fenced { try await $0.receipts(operationIDs: operationIDs) }
        publish(receipts)
        return receipts
    }

    private func removeObserver(_ id: UUID) { observers[id] = nil }
    private func removeChangeObserver(_ id: UUID) { changeObservers[id] = nil }
    private func publish(_ receipts: [NodeCalendarReceipt]) {
        guard valid else { return }
        for receipt in receipts where observedReceipts[receipt.operationID] != receipt {
            observedReceipts[receipt.operationID] = receipt
            observers.values.forEach { $0.yield(receipt) }
        }
    }
    private func fenced<T: Sendable>(_ action: @Sendable (any CalendarServing) async throws -> T) async throws -> T {
        let started = generation
        guard valid else { throw CancellationError() }
        if busy { await withCheckedContinuation { waiters.append($0) } }
        else { busy = true }
        defer {
            if waiters.isEmpty { busy = false } else { waiters.removeFirst().resume() }
        }
        try Task.checkCancellation()
        guard valid, generation == started else { throw CancellationError() }
        let result = try await action(inner)
        try Task.checkCancellation()
        guard valid, generation == started else { throw CancellationError() }
        return result
    }
}
