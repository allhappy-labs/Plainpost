import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// One undo stack for mail actions on both apps (client-runtime design §2.5, O1 b): the core's stack (`UndoStack`, at
/// most 20 entries, each open 10 minutes), read through `MailIntentTransport`, plus what this session did itself.
/// It drives the "Done · Undo" toast (`toast`), ⌘Z and ⌘K's Undo (`undoNewest`), and the iPhone's toast hosts.
///
/// A change is in the store from the moment it is made (the core journals and shows it), so nothing here holds or
/// commits anything: Undo asks the core to cancel the change while its window is open, and to invert it after. This
/// session's actions carry what Undo does on screen too (`LocalAction.undone`: the rows' local patch, the place the
/// user was). Entries made elsewhere (another window, Ask Mail, an MCP client) are listed from the core's stack,
/// titled as theirs, and undone by their entry ID.
///
/// The features still in Swift (labels, a reminder batch, a sender's split move, block, mute, a discarded draft and
/// Undo Send) register a host kind (`registerHost`): an in-memory entry whose Undo the feature performs, on the same
/// stack, so ⌘Z undoes whichever came last with no priority between sources (§2.5, slice A6). Each moves to a core
/// kind when the feature moves into the core (#30). A host entry stays as long as its source can still undo it: the
/// stack's ten minutes when its Undo needs nothing but what it captured (labels, a split move, a discarded draft), or
/// until the source ends it (`endHost`: its toast or window went, the send left).
@MainActor
final class UndoLedger: ObservableObject {
    /// How long an entry stays undoable, as the core keeps it (O1 b).
    static let entryLifetime: TimeInterval = 10 * 60
    /// How many entries the stack keeps (O1 b).
    static let depth = 20

    /// What a host entry undoes: a feature still in Swift (client-runtime §2.5).
    enum HostKind: String, CaseIterable, Sendable {
        case labels, snooze, splitMove, block, mute, draftDiscard, undoSend
    }

    /// One undoable thing, newest first in `entries`.
    struct Entry: Identifiable, Equatable {
        enum State: Equatable { case open, undoing, undone, expired }

        /// The core's entry ID, this session's own ID for a batch (which the core has no single entry for), or a
        /// host entry's.
        let id: String
        let title: String
        let madeAt: Date
        let expiresAt: Date
        var state: State
        /// The feature a host entry belongs to; nil for mail actions.
        var hostKind: HostKind? = nil

        func isOpen(at now: Date) -> Bool { state == .open && now < expiresAt }
    }

    /// The toast for the newest of this session's actions, while its undo window is open.
    struct Toast: Identifiable, Equatable {
        let id: String
        let model: MailUndoToastModel
        let madeAt: Date
        /// The Undo button's identifier when the feature keeps its own (the iPhone's label toast).
        var buttonIdentifier: String? = nil
    }

    /// A host entry: what the feature's Undo does. It runs on the main actor; it says whether it took the change back
    /// (false leaves the entry open to try again, and the feature says why).
    struct HostAction {
        let kind: HostKind
        /// When the feature can no longer undo it; nil: the stack's ten minutes.
        var expiresAt: Date? = nil
        var undo: @MainActor () async -> Bool
    }

    /// What this session's action asks of Undo: the changes it made, how to take them back, and what to put back on
    /// screen once they are.
    struct LocalAction {
        /// Every change the action made (its rows and the conversations' other messages), in the order made.
        var operationIDs: [String]
        /// Its core undo entries once the core answered: one per `PerformAction` (agent-actions slice 9), so a
        /// conversation or a batch is one entry (several only past 500 messages).
        var coreEntryIDs: [String] = []
        /// The window's end: an action the core gave no entry can be undone only before it, by cancelling its changes.
        var windowEndsAt: Date
        /// The backend calls that made the changes; Undo waits for them (an Undo right after the tap).
        var made: Task<Void, Never>?
        /// The rows come back on screen: called once the core took the changes back.
        var undone: @MainActor (_ succeeded: Bool) -> Void
    }

    @Published private(set) var entries: [Entry] = []
    @Published private(set) var toast: Toast?

    private var local: [String: LocalAction] = [:]
    private var hosts: [String: HostAction] = [:]
    /// Core entries that belong to one of this session's actions (folded into it, so the stack shows it once).
    private var foldedCoreEntries: [String: String] = [:]

    /// Where Undo and cancel go and the stack is read; nil without a store-first route (the ledger is then empty).
    var transport: (any MailIntentTransport)?
    /// Shows a failed Undo.
    var reportFailure: @MainActor (String) -> Void = { _ in }
    /// The clock; tests set it.
    var now: () -> Date = Date.init

    init(transport: (any MailIntentTransport)? = nil) {
        self.transport = transport
    }

    static let expiredMessage = "This can no longer be undone."
    static let failedMessage = "Couldn’t undo this change."

    // MARK: Registering

    /// Records this session's action, which shows its toast for `toastLifetime` (its undo window; the window's toast
    /// slot times it). Returns its ID.
    @discardableResult
    func register(
        _ action: LocalAction, title model: MailUndoToastModel, toastLifetime: Duration?
    ) -> String {
        let id = "local:\(UUID().uuidString.lowercased())"
        let madeAt = now()
        let expiresAt = madeAt.addingTimeInterval(Self.entryLifetime)
        local[id] = action
        entries.insert(Entry(id: id, title: model.title, madeAt: madeAt, expiresAt: expiresAt, state: .open), at: 0)
        trim()
        if let toastLifetime {
            var shown = model
            shown.lifetime = toastLifetime
            toast = Toast(id: id, model: shown, madeAt: madeAt)
        }
        return id
    }

    /// More changes of the action (a conversation's other messages, found once the action started).
    func addOperations(_ operationIDs: [String], to id: String) {
        guard local[id] != nil, !operationIDs.isEmpty else { return }
        local[id]?.operationIDs += operationIDs
    }

    /// Fires once an action's backend calls are done: Undo waits for it, so a change still on its way to the core
    /// is undone once it is there, never before.
    @MainActor
    final class MadeSignal {
        private var fired = false
        private var waiters: [CheckedContinuation<Void, Never>] = []

        func wait() async {
            if fired { return }
            await withCheckedContinuation { waiters.append($0) }
        }

        func fire() {
            fired = true
            let waiting = waiters
            waiters = []
            for waiter in waiting { waiter.resume() }
        }
    }

    /// The core answered for one of the action's changes: its undo entry, folded into the action.
    func attach(coreEntryID: String, to id: String) {
        guard local[id] != nil else { return }
        local[id]?.coreEntryIDs.append(coreEntryID)
        foldedCoreEntries[coreEntryID] = id
    }

    /// The action made no change after all (every backend call failed): it leaves the stack and its toast goes.
    func withdraw(_ id: String) {
        local[id] = nil
        hosts[id] = nil
        entries.removeAll { $0.id == id }
        if toast?.id == id { dismissToast() }
    }

    // MARK: Host kinds

    /// Records a feature's undoable change (a host kind). With `toast`, it shows the ledger's toast for the model's
    /// lifetime, taking the place of an older one; without, the feature shows its own and ⌘Z still finds it here.
    /// Returns its ID, which the feature keeps to end it (`endHost`).
    @discardableResult
    func registerHost(
        _ action: HostAction, title: String, toast model: MailUndoToastModel? = nil, buttonIdentifier: String? = nil
    ) -> String {
        let id = "host:\(action.kind.rawValue):\(UUID().uuidString.lowercased())"
        let madeAt = now()
        let expiresAt = action.expiresAt ?? madeAt.addingTimeInterval(Self.entryLifetime)
        hosts[id] = action
        entries.insert(
            Entry(id: id, title: title, madeAt: madeAt, expiresAt: expiresAt, state: .open, hostKind: action.kind), at: 0
        )
        trim()
        if let model {
            toast = Toast(id: id, model: model, madeAt: madeAt, buttonIdentifier: buttonIdentifier)
        }
        return id
    }

    /// The feature can no longer undo it (its toast or window went, the send left, it was undone there): it leaves
    /// the stack. Nothing for an ID that isn't there.
    func endHost(_ id: String?) {
        guard let id, hosts[id] != nil || entries.contains(where: { $0.id == id }) else { return }
        withdraw(id)
    }

    /// Whether `id` is still on the stack and can be undone.
    func isOpen(_ id: String?) -> Bool {
        guard let id else { return false }
        let at = now()
        return entries.contains { $0.id == id && $0.isOpen(at: at) }
    }

    // MARK: The toast

    /// The toast goes (its time was up in the window's toast slot, it was dismissed, or a newer toast took its place).
    /// Its entry stays undoable with ⌘Z until it expires; nothing is committed, since the core already holds the change.
    func dismissToast(_ id: String? = nil) {
        guard id == nil || toast?.id == id else { return }
        toast = nil
    }

    // MARK: Undo

    /// The newest open entry: this session's, or one from the core's stack (another window, Ask Mail, MCP). Reads
    /// the core's stack first, so ⌘Z sees what was done elsewhere.
    func newestOpen() -> Entry? {
        refresh()
        let at = now()
        return entries.first { $0.isOpen(at: at) }
    }

    /// Whether ⌘Z has something to undo, from what is known without a read.
    var canUndo: Bool {
        let at = now()
        return entries.contains { $0.isOpen(at: at) }
    }

    /// ⌘Z: undoes the newest open entry. Returns whether there was one.
    @discardableResult
    func undoNewest() -> Bool {
        guard let entry = newestOpen() else { return false }
        undo(entry.id, by: .person(.shortcut))
        return true
    }

    /// Undoes `id` (the toast's Undo, ⌘Z) as `actor`: the person who pressed it, whoever made the change (the core
    /// decides and journals the inverse as them). Its toast goes at once; the rows come back when the core has them back.
    /// Returns the task that undoes it, which says whether it was taken back; nil when `id` isn't open.
    @discardableResult
    func undo(_ id: String, by actor: CoreMailActions.Actor = .person(.ui)) -> Task<Bool, Never>? {
        guard let index = entries.firstIndex(where: { $0.id == id }), entries[index].isOpen(at: now()) else { return nil }
        entries[index].state = .undoing
        if toast?.id == id { dismissToast() }
        if let host = hosts[id] { return undoHost(id, host) }
        let action = local[id]
        let transport = transport
        return Task { [weak self] in
            let succeeded: Bool
            let failure: String?
            if let action {
                await action.made?.value
                (succeeded, failure) = await Self.undo(
                    self?.local[id] ?? action, by: actor, transport: transport, at: self?.now() ?? Date())
            } else {
                (succeeded, failure) = await Self.undoCoreEntry(id, by: actor, transport: transport)
            }
            guard let self else { return succeeded }
            if let index = self.entries.firstIndex(where: { $0.id == id }) {
                self.entries[index].state = succeeded ? .undone : (failure == Self.expiredMessage ? .expired : .open)
            }
            (self.local[id] ?? action)?.undone(succeeded)
            if succeeded { self.local[id] = nil }
            if let failure { self.reportFailure(failure) }
            return succeeded
        }
    }

    /// Undoes `id` as `actor` and waits: whether it was taken back. An entry this session hasn't listed yet (Ask Mail's,
    /// made a moment ago in another window) is read from the core's stack first. False when it isn't open.
    func undoAndWait(_ id: String, by actor: CoreMailActions.Actor = .person(.ui)) async -> Bool {
        if !entries.contains(where: { $0.id == id }) { refresh() }
        guard let task = undo(id, by: actor) else { return false }
        return await task.value
    }

    /// A host entry: the feature's own Undo. It may end the entry itself while it runs (its toast goes).
    private func undoHost(_ id: String, _ host: HostAction) -> Task<Bool, Never> {
        Task { [weak self] in
            let succeeded = await host.undo()
            guard let self else { return succeeded }
            if let index = self.entries.firstIndex(where: { $0.id == id }), self.entries[index].state == .undoing {
                self.entries[index].state = succeeded ? .undone : .open
            }
            if succeeded { self.hosts[id] = nil }
            return succeeded
        }
    }

    /// This session's action: its core entries undone (cancel inside the window, inverse after), or, when the core
    /// gave it none, its changes cancelled while the window is open. A change already gone from the entry's reach (it ended, or was undone) doesn't fail it.
    private static func undo(
        _ action: LocalAction, by actor: CoreMailActions.Actor, transport: (any MailIntentTransport)?, at now: Date
    ) async -> (Bool, String?) {
        guard let transport else { return (false, failedMessage) }
        if action.coreEntryIDs.isEmpty {
            guard now < action.windowEndsAt else { return (false, expiredMessage) }
            var cancelled = 0
            for operationID in action.operationIDs {
                if (try? await transport.cancel(operationID: operationID)) == true { cancelled += 1 }
            }
            return cancelled > 0 ? (true, nil) : (false, expiredMessage)
        }
        var undone = 0
        var last: String?
        for entryID in action.coreEntryIDs {
            let (succeeded, failure) = await undoCoreEntry(entryID, by: actor, transport: transport)
            if succeeded { undone += 1 } else { last = failure }
        }
        return undone > 0 ? (true, nil) : (false, last ?? failedMessage)
    }

    private static func undoCoreEntry(
        _ entryID: String, by actor: CoreMailActions.Actor, transport: (any MailIntentTransport)?
    ) async -> (Bool, String?) {
        guard let transport else { return (false, failedMessage) }
        do {
            _ = try await transport.undo(entryID: entryID, actor: actor)
            return (true, nil)
        } catch let refusal as MailCoreRefusal {
            switch refusal.code {
            case .alreadyUndone: return (true, nil)
            case .undoExpired, .notFound: return (false, expiredMessage)
            default: return (false, failedMessage)
            }
        } catch {
            return (false, failedMessage)
        }
    }

    // MARK: The core's stack

    /// Reads the core's stack and merges it: entries made elsewhere join, the states of this session's follow (an
    /// entry expired or undone in another window). A failed read leaves what is known.
    func refresh() {
        guard let transport, let stack = try? transport.undoStack() else {
            expire()
            return
        }
        let at = now()
        var merged: [Entry] = []
        var seenLocal = Set<String>()
        for core in stack {
            let state: Entry.State = switch core.state {
            case .open: .open
            case .undone: .undone
            case .expired: .expired
            }
            if let localID = foldedCoreEntries[core.id] {
                // This session's action: listed once, at its own place.
                guard seenLocal.insert(localID).inserted, let mine = entries.first(where: { $0.id == localID }) else { continue }
                var entry = mine
                if entry.state == .open, state != .open { entry.state = state }
                merged.append(entry)
            } else {
                merged.append(Entry(
                    id: core.id, title: core.title, madeAt: Date(timeIntervalSince1970: core.createdAt),
                    expiresAt: Date(timeIntervalSince1970: core.expiresAt), state: state
                ))
            }
        }
        // This session's entries the core doesn't list (a batch, not answered yet, a host kind) keep their place.
        for entry in entries where (entry.id.hasPrefix("local:") || entry.hostKind != nil) && !seenLocal.contains(entry.id) {
            merged.append(entry)
        }
        merged.sort { $0.madeAt > $1.madeAt }
        entries = merged
        expire(at: at)
        trim()
    }

    private func expire(at now: Date? = nil) {
        let at = now ?? self.now()
        for index in entries.indices where entries[index].state == .open && at >= entries[index].expiresAt {
            entries[index].state = .expired
        }
    }

    private func trim() {
        guard entries.count > Self.depth else { return }
        for entry in entries[Self.depth...] {
            local[entry.id] = nil
            hosts[entry.id] = nil
        }
        entries.removeLast(entries.count - Self.depth)
    }
}

/// O5 b: a quiet "Waiting to sync" in the status line once a change has waited 10 s past its window, on both apps.
/// It follows this session's store-first changes by the core's word, not on a timer: a change a router pass ended
/// (`MailIntentEnded`, `CoreChangeSignal.mailIntentEnded`; the iPhone's engine posts it in process, the Mac's service
/// forwards it) goes without a read, and a journal write (`.operations`, the change log's `intentChanged`) reads the
/// followed rows (`MailIntents`) again, for the ends that aren't a pass's (a Sync Node settling a change it admitted).
/// The one wake is the quiet delay's deadline, which reads the rows once before the status shows. No safety re-read:
/// the change log is replayed by seq on both apps, so a journal write isn't missed. A change the core gave up on
/// (its message is back) is reported once.
@MainActor
final class QueuedMailChanges: ObservableObject {
    static let quietDelay: TimeInterval = 10
    static let statusText = "Waiting to sync"
    static let failedMessage = "Couldn’t make a change. The message is back where it was."

    /// The status line's text, or nil.
    @Published private(set) var status: String?

    private struct Tracked { let leavesAt: Date }
    private var tracked: [String: Tracked] = [:]
    private var deadline: Task<Void, Never>?
    private var following: (center: NotificationCenter?, token: NSObjectProtocol?, operations: AnyCancellable?)?

    var transport: (any MailIntentTransport)?
    var reportFailure: @MainActor (String) -> Void = { _ in }
    var now: () -> Date = Date.init
    var sleep: @Sendable (Duration) async -> Void = { try? await Task.sleep(for: $0) }

    init(transport: (any MailIntentTransport)? = nil) {
        self.transport = transport
    }

    isolated deinit {
        deadline?.cancel()
        unfollow()
    }

    /// Follows the writer core's events (`coreChanges`, `CoreChangeSignal.appCenter`) and the journal's writes
    /// (`operations`: the session's `MailStoreChangeMonitor.operationRevision`). Replaces an earlier follow.
    func follow<Operations: Publisher<Void, Never>>(coreChanges: NotificationCenter?, operations: Operations) {
        unfollow()
        let token = coreChanges?.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] note in
            guard case .mailIntentEnded(let ended)? = CoreChangeSignal.event(from: note) else { return }
            Task { @MainActor in self?.ended(ended) }
        }
        let journal = operations.sink { [weak self] in self?.journalChanged() }
        following = (coreChanges, token, journal)
    }

    private func unfollow() {
        if let following, let token = following.token { following.center?.removeObserver(token) }
        following?.operations?.cancel()
        following = nil
    }

    /// Follows a change the core hasn't settled yet: one in its window (`leavesAt`) or one that left and waits for
    /// the provider or the Node.
    func track(_ receipt: MailIntentReceipt) {
        guard !receipt.settled, transport != nil else { return }
        tracked[receipt.operationID] = Tracked(leavesAt: receipt.leavesAt ?? now())
        publish()
    }

    /// An undone change: no longer followed.
    func forget(_ operationIDs: [String]) {
        for operationID in operationIDs { tracked[operationID] = nil }
        publish()
    }

    /// A router pass ended a change (`MailIntentEnded`): it goes, with no read; a failed one says so.
    func ended(_ ended: CoreChangeSignal.IntentEnded) {
        guard !Self.unsettledStates.contains(ended.state), tracked.removeValue(forKey: ended.operationID) != nil else { return }
        if ended.failed { reportFailure(ended.failure ?? Self.failedMessage) }
        publish()
    }

    /// The journal was written (`.operations`): the followed rows are read again, if any.
    func journalChanged() {
        guard !tracked.isEmpty else { return }
        recheck()
    }

    /// Reads the followed changes' rows: settled ones go (a failed one says so), and the status shows while one has
    /// waited past its window by the quiet delay.
    func recheck() {
        guard let transport, !tracked.isEmpty else { return publish() }
        let ids = Array(tracked.keys)
        // A failed read: the next journal write or end reads again.
        guard let rows = try? transport.intents(ids) else { return publish() }
        let byID = Dictionary(rows.map { ($0.operationID, $0) }, uniquingKeysWith: { first, _ in first })
        for id in ids {
            guard let row = byID[id] else {
                tracked[id] = nil
                continue
            }
            if Self.unsettledStates.contains(row.state.rawValue) { continue }
            tracked[id] = nil
            if row.state == .failed, row.withdrawal == nil { reportFailure(Self.failedMessage) }
        }
        publish()
    }

    private static let unsettledStates: Set<String> = [
        CoreAPIV1.MailIntentState.pending, .dispatching, .admitted, .uncertain,
    ].reduce(into: []) { $0.insert($1.rawValue) }

    /// The status from what is followed now, and the deadline's wake for the next change that hasn't waited the
    /// quiet delay yet.
    private func publish() {
        let at = now()
        let waiting = tracked.values.contains { at.timeIntervalSince($0.leavesAt) >= Self.quietDelay }
        let text = waiting ? Self.statusText : nil
        if status != text { status = text }
        deadline?.cancel()
        deadline = nil
        guard let due = tracked.values.map({ $0.leavesAt.addingTimeInterval(Self.quietDelay) }).filter({ $0 > at }).min() else {
            return
        }
        let wait = due.timeIntervalSince(at)
        let sleep = sleep
        deadline = Task { [weak self] in
            await sleep(.milliseconds(Int((wait * 1_000).rounded(.up))))
            guard !Task.isCancelled, let self else { return }
            self.deadline = nil
            self.recheck()
        }
    }
}
