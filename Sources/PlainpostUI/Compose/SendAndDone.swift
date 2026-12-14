import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// Send & Done (⇧⌘↩ on the Mac, the send options on the iPhone): the conversation to mark Done once the reply (or
/// forward) goes out, and the mailbox window it was written in (an inline reply's), nil for a compose window.
/// `armID` names it in the core (`ArmSendAndDone`), which marks it Done (docs/plans/2026-11-29-parity-core-design.md).
public struct SendAndDoneTarget: Equatable, Sendable {
    public let messageID: String
    public let originWindowID: UUID?
    public let armID: String

    public init(messageID: String, originWindowID: UUID?, armID: String = "sd-" + UUID().uuidString.lowercased()) {
        self.messageID = messageID
        self.originWindowID = originWindowID
        self.armID = armID
    }
}

/// What a Send & Done takes, as the window showing it Done hides it (`MailConversationReach.of` for Done): the message
/// alone (a message opened from Ask Mail's list), or its conversation's Inbox copies, where `requireMember` takes
/// nothing along for a row not in the Inbox itself (a threaded list's). The core reads that much when it is armed, so
/// what the window hid is what it archives, and a reply that lands later stays.
public enum SendAndDoneReach: Equatable, Sendable {
    case message
    case conversation(requireMember: Bool)

    /// The reader's: an open conversation (the iPhone's, a Mac window's), and a Done no window shows.
    public static let reader = SendAndDoneReach.conversation(requireMember: false)

    /// The reach of a Done shown under `scope`.
    static func of(scope: MailActionScope) -> SendAndDoneReach {
        guard case let .mailbox(_, requireMember)? = MailConversationReach.of(
            .archive, scope: scope, shownIn: nil, rowsSource: nil, isNotDone: false
        ) else { return .message }
        return .conversation(requireMember: requireMember)
    }

    var wire: CoreAPIV1.SendAndDoneReach {
        switch self {
        case .message: .init(scope: .message)
        case let .conversation(requireMember): .init(scope: .conversation, requireMember: requireMember)
        }
    }
}

/// The core's Send & Done (`ArmSendAndDone`, its end): the core marks the conversation Done once the send went out
/// (or was handed to a scheduler), on both apps, so the app may be closed meanwhile. The shell only shows it.
@MainActor
public protocol SendAndDoneArming: AnyObject {
    /// Arms the Done of `target` once the sends of `jobIDs` went out (the core tells each one's route; none: the send
    /// already went, so it is made now), taking `reach`. Arming an ID again keeps what it waits for and adds the jobs
    /// it didn't name. False when the core didn't answer that it took it.
    func arm(_ target: SendAndDoneTarget, accountID: AccountID, jobIDs: [String], reach: SendAndDoneReach) async -> Bool
    /// How the core's Done of `armID` ended; waits for it.
    func end(of armID: String) async -> CoreMadeAction
}

/// `SendAndDoneArming` over the app's mail store: the writer core's `ArmSendAndDone` (the Mac app's over its service),
/// and the end from the core's `SendAndDoneEnded` event, with a slow read of `SendAndDoneStatus` as the backstop for
/// an event missed (a distributed notification dropped, the app relaunched).
@MainActor
public final class CoreSendAndDone: SendAndDoneArming {
    private let store: SQLiteMailStore
    private let undoWindow: @MainActor () -> Duration
    /// The folders a conversation's Done leaves out, as the window's sibling read leaves them out; nil when they
    /// can't be read (the Done then takes the message alone, as the window takes nothing along).
    private let leftOut: @MainActor () async -> CoreAPIV1.ConversationLeftOut?
    private let centers: [NotificationCenter]
    /// The longest an end is waited for: the core gives up on a send after a day.
    private let longestWait: Duration
    /// A read without an event, while an end is awaited.
    private let backstop: Duration
    /// `SendAndDoneStatus` of an ID (nil: the core doesn't hold it); throws when it couldn't be read.
    private let readStatus: @Sendable (String) throws -> CoreAPIV1.SendAndDoneStatusResult?

    public convenience init(store: SQLiteMailStore, leftOut: @escaping @MainActor () async -> CoreAPIV1.ConversationLeftOut? = CoreSendAndDone.nothingLeftOut) {
        self.init(store: store, undoWindow: { MessageActionController.rootCommitDelay.resolve() }, leftOut: leftOut)
    }

    init(store: SQLiteMailStore, undoWindow: @escaping @MainActor () -> Duration,
         leftOut: @escaping @MainActor () async -> CoreAPIV1.ConversationLeftOut? = CoreSendAndDone.nothingLeftOut,
         centers: [NotificationCenter] = CoreSendAndDone.defaultCenters, longestWait: Duration = .seconds(86_400 + 600),
         backstop: Duration = .seconds(60),
         readStatus: (@Sendable (String) throws -> CoreAPIV1.SendAndDoneStatusResult?)? = nil) {
        self.readStatus = readStatus ?? { [store] id in try store.coreReads().sendAndDoneStatus(id: id) }
        self.store = store
        self.undoWindow = undoWindow
        self.leftOut = leftOut
        self.centers = centers
        self.longestWait = longestWait
        self.backstop = backstop
    }

    /// No folder left out (a store without folders to leave out).
    public static func nothingLeftOut() async -> CoreAPIV1.ConversationLeftOut? {
        CoreAPIV1.ConversationLeftOut(folders: [], ownAddresses: [])
    }

    /// Where a Send & Done's end is heard: the core's events (the service's, and an in-process core's).
    static var defaultCenters: [NotificationCenter] {
        var centers: [NotificationCenter] = [CoreChangeSignal.appCenter]
        if !centers.contains(where: { $0 === NotificationCenter.default }) { centers.append(.default) }
        return centers
    }

    public func arm(_ target: SendAndDoneTarget, accountID: AccountID, jobIDs: [String], reach: SendAndDoneReach) async -> Bool {
        guard let writer = store.coreMailWriter else { return false }
        let window = undoWindow()
        var reach = reach
        var left: CoreAPIV1.ConversationLeftOut?
        if case .conversation = reach {
            left = await leftOut()
            if left == nil { reach = .message }
        }
        let request = CoreAPIV1.ArmSendAndDone(
            id: target.armID, accountID: accountID.rawValue, messageID: target.messageID,
            sends: jobIDs.map { CoreAPIV1.SendAndDoneSend(jobID: $0) },
            undoWindowMs: Int(window.components.seconds * 1000 + window.components.attoseconds / 1_000_000_000_000_000),
            reach: reach.wire, leftOut: left
        )
        do {
            try await Task.detached { try writer.armSendAndDone(request) }.value
            return true
        } catch {
            return false
        }
    }

    public func end(of armID: String) async -> CoreMadeAction {
        let signals = AsyncStream<CoreMadeAction?> { continuation in
            let observers = centers.map { center in
                center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { notification in
                    guard case let .sendAndDoneEnded(ended)? = CoreChangeSignal.event(from: notification), ended.id == armID else { return }
                    continuation.yield(ended.isDone ? .made(undoEntryID: ended.undoEntryID) : .notMade)
                }
            }
            let backstop = backstop
            let ticks = Task {
                while !Task.isCancelled {
                    try? await Task.sleep(for: backstop)
                    continuation.yield(nil)
                }
            }
            let centers = centers
            let tokens = UncheckedSendableBox(observers)
            continuation.onTermination = { _ in
                ticks.cancel()
                for (center, token) in zip(centers, tokens.value) { center.removeObserver(token) }
            }
        }
        let deadline = ContinuousClock.now + longestWait
        if let ended = await status(armID) { return ended }
        for await signal in signals {
            if let signal { return signal }
            if let ended = await status(armID) { return ended }
            if ContinuousClock.now >= deadline { break }
        }
        return .notMade
    }

    /// The end the core keeps for `armID`, read off the main actor; nil while it is armed, or when the read failed
    /// (the Mac service unreachable: read again, the core may still make it). Only a Done the core doesn't hold
    /// (never armed, or dropped) is not made.
    private func status(_ armID: String) async -> CoreMadeAction? {
        let readStatus = readStatus
        return await Task.detached { () -> CoreMadeAction? in
            let status: CoreAPIV1.SendAndDoneStatusResult?
            do {
                status = try readStatus(armID)
            } catch {
                return nil
            }
            guard let status else { return .notMade }
            guard !status.armed else { return nil }
            return status.outcome == .done ? .made(undoEntryID: status.undoEntryID) : .notMade
        }.value
    }
}

/// A value carried across a `@Sendable` boundary that only the creating closure touches.
private struct UncheckedSendableBox<Value>: @unchecked Sendable {
    let value: Value
    init(_ value: Value) { self.value = value }
}

/// How a Send & Done send ended: true once it went out (sent, queued for the Sync Node, or
/// sent despite a late Undo), false when it was undone, failed or is uncertain. The Done is
/// shown at once and held on this until then.
@MainActor
public final class SendAndDoneGate {
    private var outcome: Bool?
    private var waiters: [CheckedContinuation<Bool, Never>] = []

    public init() {}

    public var result: Bool? { outcome }

    /// The core's Done of the conversation (`SendAndDoneArming.end`), set where the core makes it: the window holding
    /// the conversation Done commits on it instead of archiving itself.
    var coreEnd: (@MainActor () async -> CoreMadeAction)?

    /// Whether the core makes the Done (the window only shows it).
    var makesDoneInCore: Bool { coreEnd != nil }

    /// What the Done takes, as the window showing it hides it (set as it shows it; else the reader's).
    var reach: SendAndDoneReach = .reader

    /// How the core's Done ended: not made when the send didn't go out.
    func coreDone() async -> CoreMadeAction {
        guard await wait(), let coreEnd else { return .notMade }
        return await coreEnd()
    }

    /// Whether the send went out; waits until it is known.
    public func wait() async -> Bool {
        if let outcome { return outcome }
        return await withCheckedContinuation { waiters.append($0) }
    }

    func resolve(sent: Bool) {
        guard outcome == nil else { return }
        outcome = sent
        let waiting = waiters
        waiters = []
        waiting.forEach { $0.resume(returning: sent) }
    }
}

/// Which mailbox window marks a Send & Done conversation Done, with its toast and Undo.
enum SendAndDoneRouting {
    enum Handler: Equatable {
        case window(UUID)
        /// No mailbox window is open: the conversation is marked Done without a toast.
        case withoutToast
    }

    /// The window the inline reply was written in while it is still open; otherwise the key
    /// mailbox window, else the first one open.
    static func handler(origin: UUID?, windows: [UUID], keyWindow: UUID?) -> Handler {
        if let origin, windows.contains(origin) { return .window(origin) }
        if let keyWindow, windows.contains(keyWindow) { return .window(keyWindow) }
        return windows.first.map(Handler.window) ?? .withoutToast
    }
}

/// The open mailbox windows, in the order they opened, each with its own Done.
@MainActor
final class MailboxWindowRegistry {
    static let shared = MailboxWindowRegistry()

    private struct Entry {
        let id: UUID
        let isKey: @MainActor () -> Bool
        let markDone: @MainActor (String, SendAndDoneGate) -> Void
        let offerUndoOfDiscard: @MainActor (ComposerRestoreSnapshot) -> Void
        let keepDictation: @MainActor (String) -> Void
    }

    private var entries: [Entry] = []

    func register(
        id: UUID, isKey: @escaping @MainActor () -> Bool, markDone: @escaping @MainActor (String, SendAndDoneGate) -> Void,
        offerUndoOfDiscard: @escaping @MainActor (ComposerRestoreSnapshot) -> Void = { _ in },
        keepDictation: @escaping @MainActor (String) -> Void = { _ in }
    ) {
        entries.removeAll { $0.id == id }
        entries.append(Entry(id: id, isKey: isKey, markDone: markDone, offerUndoOfDiscard: offerUndoOfDiscard,
                             keepDictation: keepDictation))
    }

    /// A compose window's discard shows its toast in the key mailbox window, else the newest.
    func offerUndoOfDiscard(_ snapshot: ComposerRestoreSnapshot) {
        (entries.first { $0.isKey() } ?? entries.last)?.offerUndoOfDiscard(snapshot)
    }

    /// Whether a mailbox window could show a toast.
    var hasWindow: Bool { !entries.isEmpty }

    /// Words whose draft is gone: the key mailbox window, else the newest, offers them. False
    /// with no mailbox window.
    func keepDictation(_ transcript: String) -> Bool {
        guard let entry = entries.first(where: { $0.isKey() }) ?? entries.last else { return false }
        entry.keepDictation(transcript)
        return true
    }

    func unregister(id: UUID) {
        entries.removeAll { $0.id == id }
    }

    /// Hands the conversation to the window `SendAndDoneRouting` picks, which shows it Done
    /// at once and holds the change on `gate`. False when no mailbox window is open.
    @discardableResult
    func markDone(_ target: SendAndDoneTarget, gate: SendAndDoneGate) -> Bool {
        let handler = SendAndDoneRouting.handler(
            origin: target.originWindowID, windows: entries.map(\.id), keyWindow: entries.first { $0.isKey() }?.id
        )
        guard case .window(let id) = handler, let entry = entries.first(where: { $0.id == id }) else { return false }
        entry.markDone(target.messageID, gate)
        return true
    }
}
