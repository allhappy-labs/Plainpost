import Foundation
import PlainpostProtocolTypes
import Synchronization

/// The queue between the core's event router and `PlainpostCore.events`' one consumer (FFI-2). The consumer works
/// each event synchronously (a MailboxChanged costs a change-log read), so during a sync burst or a Node mirror
/// catch-up the core can emit far faster than it drains. Before, a drop-oldest buffer of 1024 then lost whatever
/// kind was oldest: a NewMail (a missed notification), an AccountState (no Sign In Again), a Job* (a lost Undo Send
/// or reminder), a NodeTrustSignal.
///
/// Now nothing meaningful is dropped, and the high-volume kinds don't pile up:
/// - `MailboxChanged` coalesces per account and mailbox while it waits: one entry, with the highest seq (the
///   consumer replays the change log up to it, so the lower seqs add nothing).
/// - `SyncState` coalesces per account and mailbox: the latest state replaces the one waiting.
/// - `StoreReset` is a barrier: the change log's seqs start over after it, so nothing coalesces across it.
/// - `LogEvent`s and `CallResult`s keep the newest 256 waiting between them: the router has already written each
///   log to the unified log and handed each result to its submitter, so these copies are for observers (tests). An
///   older one waiting past that is dropped and counted.
/// - Every other kind is kept, in order: NewMail, AccountState, the Job*, NodeTrust*, AccountsChanged,
///   StoreReset, CalendarChanged, the Node client's states and commits, CoreFault.
///
/// A coalesced entry keeps the place of the first one it absorbed, so a burst can't starve it, and order holds
/// between the kinds. Past a runaway bound (a consumer that never iterates) the oldest entries go, counted.
final class CoreEventBuffer: Sendable {
    /// The LogEvents and CallResults that may wait (`isLog`: the bounded kinds).
    static let logLimit = 256
    static let runawayLimit = 100_000

    private enum Slot: Hashable {
        case mailbox(account: String, mailbox: String?)
        case sync(account: String, mailbox: String?)
    }

    private struct Entry {
        var event: CoreEvent
        let slot: Slot?
        let isLog: Bool
    }

    private struct State {
        /// A window over the queue: `entries[start...]` wait, and `entries[i]` is absolute position `base + i`.
        /// nil is an entry already taken or dropped.
        var entries: [Entry?] = []
        var start = 0
        var base = 0
        var live = 0
        /// The waiting coalesced entries' absolute positions.
        var slots: [Slot: Int] = [:]
        /// The logs' absolute positions in arrival order (some may be taken or dropped already), and how many wait.
        var logs: [Int] = []
        var logsStart = 0
        var waitingLogs = 0
        var waiters: [(id: UInt64, continuation: CheckedContinuation<CoreEvent?, Never>)] = []
        var nextWaiter: UInt64 = 0
        var finished = false

        func entry(at position: Int) -> Entry? {
            let index = position - base
            guard index >= start, index < entries.count else { return nil }
            return entries[index]
        }
    }

    private let state = Mutex(State())
    private let dropped: @Sendable () -> Void

    init(onDrop dropped: @escaping @Sendable () -> Void = {}) {
        self.dropped = dropped
    }

    /// The stream its consumer iterates: each `next()` takes the oldest waiting entry.
    func stream() -> AsyncStream<CoreEvent> {
        AsyncStream(unfolding: { [self] in await next() })
    }

    func append(_ event: CoreEvent) {
        let delivery: (CheckedContinuation<CoreEvent?, Never>, CoreEvent)? = state.withLock { state in
            guard !state.finished else { return nil }
            if !state.waiters.isEmpty, state.live == 0 {
                return (state.waiters.removeFirst().continuation, event)
            }
            var drops = 0
            Self.enqueue(event, into: &state, drops: &drops)
            for _ in 0..<drops { dropped() }
            return nil
        }
        if let (continuation, event) = delivery { continuation.resume(returning: event) }
    }

    /// No more events: the consumer gets what waits, then the end.
    func finish() {
        let waiters = state.withLock { state in
            state.finished = true
            guard state.live == 0 else { return [CheckedContinuation<CoreEvent?, Never>]() }
            defer { state.waiters = [] }
            return state.waiters.map(\.continuation)
        }
        for waiter in waiters { waiter.resume(returning: nil) }
    }

    /// The oldest waiting event, or nil once finished and drained (or when the consumer is cancelled).
    func next() async -> CoreEvent? {
        if let ready = state.withLock({ Self.take(from: &$0) }) { return ready }
        let id = state.withLock { state in
            defer { state.nextWaiter += 1 }
            return state.nextWaiter
        }
        return await withTaskCancellationHandler {
            await withCheckedContinuation { (continuation: CheckedContinuation<CoreEvent?, Never>) in
                let immediate: CoreEvent?? = state.withLock { state in
                    if let ready = Self.take(from: &state) { return .some(ready) }
                    if state.finished || Task.isCancelled { return .some(nil) }
                    state.waiters.append((id, continuation))
                    return .none
                }
                if case .some(let value) = immediate { continuation.resume(returning: value) }
            }
        } onCancel: {
            let waiter = state.withLock { state -> CheckedContinuation<CoreEvent?, Never>? in
                guard let index = state.waiters.firstIndex(where: { $0.id == id }) else { return nil }
                return state.waiters.remove(at: index).continuation
            }
            waiter?.resume(returning: nil)
        }
    }

    /// Entries waiting (tests).
    var pendingCount: Int { state.withLock { $0.live } }

    private static func slot(of event: CoreEvent) -> Slot? {
        switch event.event {
        case .mailboxChanged(let changed): .mailbox(account: changed.accountID, mailbox: changed.mailbox)
        case .syncState(let sync): .sync(account: sync.accountID, mailbox: sync.mailbox)
        default: nil
        }
    }

    private static func enqueue(_ event: CoreEvent, into state: inout State, drops: inout Int) {
        if case .storeReset = event.event { state.slots = [:] }
        let slot = slot(of: event)
        if let slot, let position = state.slots[slot], let waiting = state.entry(at: position) {
            state.entries[position - state.base]?.event = merged(waiting.event, event)
            return
        }
        let position = state.base + state.entries.count
        var isLog = false
        switch event.event {
        case .log, .callResult: isLog = true
        default: break
        }
        state.entries.append(Entry(event: event, slot: slot, isLog: isLog))
        state.live += 1
        if let slot { state.slots[slot] = position }
        if isLog {
            state.logs.append(position)
            state.waitingLogs += 1
            while state.waitingLogs > logLimit, state.logsStart < state.logs.count {
                let oldest = state.logs[state.logsStart]
                state.logsStart += 1
                if state.entry(at: oldest) != nil {
                    drop(at: oldest, in: &state)
                    drops += 1
                }
            }
            compactLogs(&state)
        }
        while state.live > runawayLimit {
            while state.start < state.entries.count, state.entries[state.start] == nil { state.start += 1 }
            guard state.start < state.entries.count else { break }
            drop(at: state.base + state.start, in: &state)
            drops += 1
            state.start += 1
            compact(&state)
        }
    }

    /// MailboxChanged keeps the higher seq; SyncState the later state.
    private static func merged(_ waiting: CoreEvent, _ incoming: CoreEvent) -> CoreEvent {
        if case .mailboxChanged(let old) = waiting.event, case .mailboxChanged(let new) = incoming.event, old.seq > new.seq {
            return waiting
        }
        return incoming
    }

    private static func drop(at position: Int, in state: inout State) {
        guard let entry = state.entry(at: position) else { return }
        state.entries[position - state.base] = nil
        state.live -= 1
        if let slot = entry.slot, state.slots[slot] == position { state.slots[slot] = nil }
        if entry.isLog { state.waitingLogs -= 1 }
    }

    private static func take(from state: inout State) -> CoreEvent? {
        while state.start < state.entries.count {
            let position = state.base + state.start
            let entry = state.entries[state.start]
            state.entries[state.start] = nil
            state.start += 1
            guard let entry else { continue }
            state.live -= 1
            if let slot = entry.slot, state.slots[slot] == position { state.slots[slot] = nil }
            if entry.isLog { state.waitingLogs -= 1 }
            compact(&state)
            return entry.event
        }
        compact(&state)
        return nil
    }

    /// Drops the taken front of the window once it is most of it.
    private static func compact(_ state: inout State) {
        if state.start == state.entries.count {
            state.base += state.start
            state.entries.removeAll(keepingCapacity: true)
            state.start = 0
        } else if state.start > 1024, state.start * 2 > state.entries.count {
            state.entries.removeFirst(state.start)
            state.base += state.start
            state.start = 0
        }
        compactLogs(&state)
    }

    private static func compactLogs(_ state: inout State) {
        let head = state.base + state.start
        while state.logsStart < state.logs.count, state.logs[state.logsStart] < head { state.logsStart += 1 }
        if state.logsStart == state.logs.count {
            state.logs.removeAll(keepingCapacity: true)
            state.logsStart = 0
        } else if state.logsStart > 1024, state.logsStart * 2 > state.logs.count {
            state.logs.removeFirst(state.logsStart)
            state.logsStart = 0
        }
    }
}
