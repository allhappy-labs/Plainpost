import Foundation
import os
import PlainpostCoreBridge
import Synchronization

/// A registry write waits for its `AccountsChanged` (core-account-registry design §7, "Mac lag"; CR-6): setup returns
/// once the core announced the account, not by polling. The event reaches the process's one consumer of its core's
/// events (`CoreMailEngine`, which also mirrors the registry into the app DB first), so a writer in the same process
/// takes a ticket before it submits and waits for the event naming the account afterwards. A core with no engine
/// reading its events (a bare test core, the Mac app's XPC client) has nothing to wait for: the submit's answer means
/// the registry committed.
public enum CoreAccountsChangedWaiters {
    /// One write's wait: taken before the submit, so an event that arrives before the answer still counts.
    final class Ticket: Sendable {
        let core: ObjectIdentifier
        let accountID: String
        private struct State {
            var seen = false
            var continuation: CheckedContinuation<Void, Never>?
        }
        private let state = Mutex(State())

        init(core: ObjectIdentifier, accountID: String) {
            self.core = core
            self.accountID = accountID
        }

        func signal() {
            let continuation: CheckedContinuation<Void, Never>? = state.withLock {
                $0.seen = true
                defer { $0.continuation = nil }
                return $0.continuation
            }
            continuation?.resume()
        }

        func wait() async {
            await withCheckedContinuation { continuation in
                let resumeNow = state.withLock { state -> Bool in
                    if state.seen { return true }
                    state.continuation = continuation
                    return false
                }
                if resumeNow { continuation.resume() }
            }
        }
    }

    private struct Registry {
        var consumers: [ObjectIdentifier: Int] = [:]
        var tickets: [ObjectIdentifier: Ticket] = [:]
    }
    private static let registry = Mutex(Registry())
    static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "account-registry")

    /// How long a write waits for its event before it goes on (the registry committed either way).
    static let timeout: Duration = .seconds(10)

    /// `core`'s events are read by an engine in this process (`CoreMailEngine` at init; `detach` at deinit).
    static func attach(_ core: PlainpostCore) {
        registry.withLock { $0.consumers[ObjectIdentifier(core), default: 0] += 1 }
    }

    static func detach(_ core: PlainpostCore) {
        registry.withLock { registry in
            let id = ObjectIdentifier(core)
            let remaining = (registry.consumers[id] ?? 1) - 1
            registry.consumers[id] = remaining > 0 ? remaining : nil
        }
    }

    /// The engine read an `AccountsChanged` from `core`: every ticket naming one of `accountIDs` is answered.
    static func post(core: PlainpostCore, accountIDs: [String]) {
        let id = ObjectIdentifier(core)
        let names = Set(accountIDs)
        let answered: [Ticket] = registry.withLock { registry in
            let matching = registry.tickets.filter { $0.value.core == id && names.contains($0.value.accountID) }
            for key in matching.keys { registry.tickets[key] = nil }
            return Array(matching.values)
        }
        for ticket in answered { ticket.signal() }
    }

    /// Runs `write` (a registry submit naming `accountID`) and then waits, at most `timeout`, for the core's
    /// `AccountsChanged` naming it; at once when no engine reads `core`'s events, or when `write` says it changed
    /// nothing (`changed` false: an `alreadyOnDevice` add).
    static func run<T: Sendable>(
        on client: any PlainpostCoreClient, accountID: String, changed: @Sendable (T) -> Bool = { _ in true },
        _ write: () async throws -> T
    ) async throws -> T {
        guard let core = client as? PlainpostCore,
              registry.withLock({ $0.consumers[ObjectIdentifier(core)] != nil }) else {
            return try await write()
        }
        let ticket = Ticket(core: ObjectIdentifier(core), accountID: accountID)
        registry.withLock { $0.tickets[ObjectIdentifier(ticket)] = ticket }
        defer { registry.withLock { _ = $0.tickets.removeValue(forKey: ObjectIdentifier(ticket)) } }
        let result = try await write()
        guard changed(result) else { return result }
        let arrived = await withTaskGroup(of: Bool.self) { group in
            group.addTask { await ticket.wait(); return true }
            group.addTask { try? await Task.sleep(for: timeout); return false }
            let first = await group.next() ?? false
            ticket.signal()
            group.cancelAll()
            return first
        }
        if !arrived {
            logger.error("No AccountsChanged for \(accountID, privacy: .public) within \(timeout, privacy: .public); going on")
        }
        return result
    }
}
