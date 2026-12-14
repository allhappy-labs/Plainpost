import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostLocalServer

public enum InboxMailAction: Hashable, Sendable {
    case markRead
    case markUnread
    case archive
    /// Moves the message to Trash. It never erases.
    case delete
    /// Erases a message in Trash. Only the "Delete Permanently" action, shown
    /// only in a recognized Trash folder, sends this.
    case deletePermanently
    case flag
    case unflag
    /// Moves the copy acted on to one of its account's folders, named by path.
    case move(to: String)
    /// Mark as Spam: moves the message to its account's Junk folder, resolved by role before
    /// the action is made (`MailboxDirectoryModel.junkMailboxPath(forAccount:)`).
    case markAsJunk(junkPath: String)
    /// Not Spam: moves a message in Junk back to its account's Inbox.
    case markNotJunk(inboxPath: String)

    public var statusMessage: String {
        switch self {
        case .markRead:
            "Marked read"
        case .markUnread:
            "Marked unread"
        case .archive:
            "Done"
        case .delete:
            "Deleted"
        case .deletePermanently:
            "Deleted permanently"
        case .flag:
            "Starred"
        case .unflag:
            "Unstarred"
        case .move:
            "Moved"
        case .markAsJunk:
            "Moved to Junk"
        case .markNotJunk:
            "Moved to Inbox"
        }
    }

    /// Archive, a move (Move, Mark as Spam, Not Spam) and both deletes take the message out of the list it's in.
    public var removesMessage: Bool {
        switch self {
        case .archive, .delete, .deletePermanently, .move, .markAsJunk, .markNotJunk: true
        case .markRead, .markUnread, .flag, .unflag: false
        }
    }

    /// The flag state the action leaves, when it changes it.
    public var flaggedChange: Bool? {
        switch self {
        case .flag: true
        case .unflag: false
        default: nil
        }
    }

    /// A fixed label for the log: never the folder a move names.
    public var diagnosticLabel: String {
        switch self {
        case .markRead: "mark-read"
        case .markUnread: "mark-unread"
        case .archive: "archive"
        case .delete: "delete"
        case .deletePermanently: "delete-permanently"
        case .flag: "flag"
        case .unflag: "unflag"
        case .move: "move"
        case .markAsJunk: "mark-junk"
        case .markNotJunk: "mark-not-junk"
        }
    }

    /// Where a move puts the message: Move, Mark as Spam and Not Spam are all moves.
    public var moveDestination: String? {
        switch self {
        case .move(let path), .markAsJunk(let path), .markNotJunk(let path): path
        default: nil
        }
    }
}

public struct InboxMailActionResult: Equatable, Sendable {
    public let messageID: MessageID
    public let action: InboxMailAction
    public let seen: Bool?
    public let mailboxPath: String?
    public let deleted: Bool
    /// For a delete on a Direct account: what it did.
    public let deleteOutcome: DeleteOutcome?
    /// For an archive on a Direct account: the copy was already in the Archive,
    /// so nothing was sent or changed.
    public let alreadyArchived: Bool
    /// A store-first action's journal row (client-runtime A5): its operation ID, undo entry and window. Nil for an
    /// action that ran provider first.
    public let intent: MailIntentReceipt?

    public init(
        messageID: MessageID,
        action: InboxMailAction,
        seen: Bool? = nil,
        mailboxPath: String? = nil,
        deleted: Bool = false,
        deleteOutcome: DeleteOutcome? = nil,
        alreadyArchived: Bool = false,
        intent: MailIntentReceipt? = nil
    ) {
        self.intent = intent
        self.messageID = messageID
        self.action = action
        self.seen = seen
        self.mailboxPath = mailboxPath
        self.deleted = deleted
        self.deleteOutcome = deleteOutcome
        self.alreadyArchived = alreadyArchived
    }
}

public enum InboxMailActionOutcome: Equatable, Sendable {
    case succeeded(InboxMailActionResult)
    /// What the person reads, and the failure's kind when it is a known one
    /// (`MailActionFailure`): the shells act on the kind (a list out of date reloads), never
    /// on the text.
    case failed(message: String, kind: MailActionFailureKind? = nil)

    /// The failure for `error`, logged (type and code only) under `action`.
    static func failed(for error: Error, action: String) -> InboxMailActionOutcome {
        .failed(message: MailActionFailure.message(for: error, action: action), kind: MailActionFailure.kind(of: error))
    }

    /// The failure's kind says the list must reload before a retry (or to show the result).
    var reloadsList: Bool {
        if case let .failed(_, kind) = self { return kind?.reloadsList == true }
        return false
    }
}

public protocol InboxMailActionHandling: Sendable {
    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult
    /// The same, naming the mailbox the user acted from, so an archive or
    /// delete touches that copy of the message and no other. Handlers that
    /// don't distinguish copies ignore it.
    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?) async throws
        -> InboxMailActionResult
    /// Where a person's actions go (`PersonMailActions`: one `PerformAction` each), where the undo ledger sends Undo
    /// and cancel and reads the stack; nil without a store-first route (every action is then this handler's).
    var intents: (any MailIntentTransport)? { get }
    /// The account and source generation the list read `messageID` under, which a person's `PerformAction` carries
    /// for the core to check (#75); nil when this handler reads no generations. Throws when it can't name one (the
    /// device-wide runtime's: no list read the message's account).
    func personActionSource(_ messageID: MessageID) throws -> PersonActionSource?
}

/// A large Done (Get Me To Zero) in as few backend calls as the backend allows. `settled`
/// reports messages as their outcome is known, for the progress line.
public protocol InboxMailBatchArchiving: Sendable {
    func archiveBatch(
        _ messageIDs: [MessageID], shownIn mailboxPath: String?,
        settled: @escaping @Sendable ([MessageID]) async -> Void
    ) async -> [MessageID: InboxMailActionOutcome]
}

public extension InboxMailActionHandling {
    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?) async throws
        -> InboxMailActionResult
    {
        try await perform(action, messageID: messageID)
    }

    var intents: (any MailIntentTransport)? { nil }

    func personActionSource(_ messageID: MessageID) throws -> PersonActionSource? { nil }
}


/// High-level inbox actions must be translated into a signed Node operation
/// before they can cross the Node mutation capability. Until that signer is
/// supplied by the account runtime, fail closed instead of routing a Node
/// account through the legacy IMAP/provider handler.
public struct NodeAuthorityInboxMailActionHandler: InboxMailActionHandling {
    static let noPermanentDeleteMessage = MailActionRefusal.noPermanentDeleteWithSyncNode.message
    private let mutations: (any MailMutationServing)?

    public init() { mutations = nil }

    public init(mutations: any MailMutationServing) {
        self.mutations = mutations
    }

    public func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        guard let mutations else {
            throw PlainpostError.validationFailed("Node mail mutations require an authenticated Node operation.")
        }
        let result: MailMutationResult
        switch action {
        case .markRead:
            result = try await mutations.perform(.setRead(messageIDs: [messageID], read: true))
        case .markUnread:
            result = try await mutations.perform(.setRead(messageIDs: [messageID], read: false))
        case .archive:
            result = try await mutations.perform(.archive(messageIDs: [messageID]))
        case .delete:
            // The Sync Node decides what a delete does; it moves to Trash and never erases.
            result = try await mutations.perform(.delete(messageIDs: [messageID]))
        case .deletePermanently:
            // As the Mac service does: the Sync Node offers no erase, so say so
            // rather than report "Deleted permanently" for a delete that isn't.
            throw PlainpostError.validationFailed(Self.noPermanentDeleteMessage)
        case .flag, .unflag:
            result = try await mutations.perform(.setFlagged(messageIDs: [messageID], flagged: action == .flag))
        case .move(let destination), .markAsJunk(let destination), .markNotJunk(let destination):
            // Spam actions are ordinary moves on the Node.
            result = try await mutations.perform(.move(messageIDs: [messageID], destinationMailboxPath: destination))
        }
        let movedTo = action.moveDestination
        return InboxMailActionResult(
            messageID: messageID,
            action: action,
            seen: action == .markRead ? true : action == .markUnread ? false : nil,
            mailboxPath: action == .archive ? "Archive" : movedTo,
            deleted: action == .delete || action == .deletePermanently || result.state == "deleted"
        )
    }
}

/// The Sync Node authority archives 100 messages per Node mutation.
extension NodeAuthorityInboxMailActionHandler: InboxMailBatchArchiving {
    public func archiveBatch(
        _ messageIDs: [MessageID], shownIn mailboxPath: String?,
        settled: @escaping @Sendable ([MessageID]) async -> Void
    ) async -> [MessageID: InboxMailActionOutcome] {
        var outcomes: [MessageID: InboxMailActionOutcome] = [:]
        let ids = Array(Set(messageIDs)).sorted { $0.rawValue.utf8.lexicographicallyPrecedes($1.rawValue.utf8) }
        for start in stride(from: 0, to: ids.count, by: 100) {
            let chunk = Array(ids[start..<min(start + 100, ids.count)])
            do {
                guard let mutations else {
                    throw PlainpostError.validationFailed("Node mail mutations require an authenticated Node operation.")
                }
                _ = try await mutations.perform(.archive(messageIDs: chunk))
                for id in chunk {
                    outcomes[id] = .succeeded(InboxMailActionResult(messageID: id, action: .archive, mailboxPath: "Archive"))
                }
            } catch {
                let failure = InboxMailActionOutcome.failed(for: error, action: "node-batch-archive")
                for id in chunk { outcomes[id] = failure }
            }
            await settled(chunk)
        }
        return outcomes
    }
}

/// A large Trash, Spam or Move in as few backend calls as the backend allows.
protocol InboxMailBatchRemoving: Sendable {
    func removeBatch(
        _ action: InboxMailAction, _ messageIDs: [MessageID],
        settled: @escaping @Sendable ([MessageID]) async -> Void
    ) async -> [MessageID: InboxMailActionOutcome]
}

/// The Sync Node authority takes 100 messages per Node mutation.
extension NodeAuthorityInboxMailActionHandler: InboxMailBatchRemoving {
    func removeBatch(
        _ action: InboxMailAction, _ messageIDs: [MessageID],
        settled: @escaping @Sendable ([MessageID]) async -> Void
    ) async -> [MessageID: InboxMailActionOutcome] {
        var outcomes: [MessageID: InboxMailActionOutcome] = [:]
        let ids = Array(Set(messageIDs)).sorted { $0.rawValue.utf8.lexicographicallyPrecedes($1.rawValue.utf8) }
        for start in stride(from: 0, to: ids.count, by: 100) {
            let chunk = Array(ids[start..<min(start + 100, ids.count)])
            do {
                guard let mutations else {
                    throw PlainpostError.validationFailed("Node mail mutations require an authenticated Node operation.")
                }
                switch action {
                case .delete:
                    _ = try await mutations.perform(.delete(messageIDs: chunk))
                case .move(let destination), .markAsJunk(let destination), .markNotJunk(let destination):
                    _ = try await mutations.perform(.move(messageIDs: chunk, destinationMailboxPath: destination))
                default:
                    throw PlainpostError.validationFailed(MailActionFailure.genericMessage)
                }
                for id in chunk {
                    outcomes[id] = .succeeded(InboxMailActionResult(
                        messageID: id, action: action, mailboxPath: action.moveDestination, deleted: action == .delete
                    ))
                }
            } catch {
                let failure = InboxMailActionOutcome.failed(for: error, action: "node-batch-\(action.diagnosticLabel)")
                for id in chunk { outcomes[id] = failure }
            }
            await settled(chunk)
        }
        return outcomes
    }
}

@MainActor
public final class InboxMailActionViewModel: ObservableObject {
    /// The messages whose provider-first action is on its way: their buttons wait. A store-first change (one with an
    /// intent) never lists here: it is in the core as soon as the call returns, in milliseconds, and its row already
    /// shows it; publishing it cost two full window updates per tap on the Mac (#47).
    @Published public private(set) var pendingMessageIDs: Set<String> = []
    /// The last action's line and result. No view shows them, so they don't publish: each change used to update the
    /// whole window (#47).
    public private(set) var statusMessage: String?
    public private(set) var lastResult: InboxMailActionResult?

    let handler: InboxMailActionHandling

    public init(handler: InboxMailActionHandling) {
        self.handler = handler
    }

    public func isPending(messageID: String) -> Bool {
        pendingMessageIDs.contains(messageID)
    }

    /// Where the undo ledger sends Undo and cancel: the handler's store-first route, if it has one.
    public var intents: (any MailIntentTransport)? { handler.intents }

    public func perform(
        _ action: InboxMailAction, messageID: String, shownIn mailboxPath: String? = nil
    ) async -> InboxMailActionOutcome {
        lastResult = nil
        statusMessage = nil
        pendingMessageIDs.insert(messageID)
        defer { pendingMessageIDs.remove(messageID) }
        do {
            let result = try await handler.perform(action, messageID: MessageID(messageID), shownIn: mailboxPath)
            lastResult = result
            // A Delete of a message already in Trash did nothing, and that is no
            // failure: the message is where a Delete puts it. Likewise an Archive of
            // a copy already in the Archive. The lists reload.
            statusMessage = result.deleteOutcome == .alreadyInTrash ? Self.alreadyInTrashMessage
                : result.alreadyArchived ? Self.alreadyArchivedMessage : action.statusMessage
            return .succeeded(result)
        } catch {
            let failure = InboxMailActionOutcome.failed(for: error, action: action.diagnosticLabel)
            if case let .failed(message, _) = failure { statusMessage = message }
            return failure
        }
    }

    static let alreadyInTrashMessage = "This message is already in Trash."
    static let alreadyArchivedMessage = "This message is already archived."

    /// Whether the handler archives a large batch itself (`InboxMailBatchArchiving`).
    public var archivesInBatches: Bool { handler is any InboxMailBatchArchiving }

    /// A large Done through the handler's batch; nil when it has none.
    public func performArchiveBatch(
        _ messageIDs: [String], shownIn mailboxPath: String?,
        settled: @escaping @MainActor ([String]) -> Void
    ) async -> [String: InboxMailActionOutcome]? {
        guard let batch = handler as? any InboxMailBatchArchiving else { return nil }
        let outcomes = await batch.archiveBatch(messageIDs.map { MessageID($0) }, shownIn: mailboxPath) { ids in
            await settled(ids.map(\.rawValue))
        }
        return Dictionary(uniqueKeysWithValues: outcomes.map { ($0.key.rawValue, $0.value) })
    }

    /// Whether the handler takes a large Trash, Spam or Move itself (`InboxMailBatchRemoving`).
    var removesInBatches: Bool { handler is any InboxMailBatchRemoving }

    /// A large Trash, Spam or Move through the handler's batch; nil when it has none.
    func performRemovalBatch(
        _ action: InboxMailAction, _ messageIDs: [String], settled: @escaping @MainActor ([String]) -> Void
    ) async -> [String: InboxMailActionOutcome]? {
        guard let batch = handler as? any InboxMailBatchRemoving else { return nil }
        let outcomes = await batch.removeBatch(action, messageIDs.map { MessageID($0) }) { ids in
            await settled(ids.map(\.rawValue))
        }
        return Dictionary(uniqueKeysWithValues: outcomes.map { ($0.key.rawValue, $0.value) })
    }

    public static func preview() -> InboxMailActionViewModel {
        InboxMailActionViewModel(handler: PreviewInboxMailActionHandler())
    }
}

private struct PreviewInboxMailActionHandler: InboxMailActionHandling {
    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        InboxMailActionResult(messageID: messageID, action: action)
    }
}
