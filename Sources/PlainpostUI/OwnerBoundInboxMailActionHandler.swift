import os
import PlainpostCore
import PlainpostDB

private let ownerBoundActionLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "mail-action")

/// The device-wide runtime's action boundary: a message is acted on only through its own
/// account, and only while that account is still the source (Direct, or Sync Node) at the
/// generation the list showing it was read with. A Direct account's message goes to
/// `underlying`, a Sync Node account's to the device's Sync Node. It never falls through to
/// another account or source.
public struct OwnerBoundInboxMailActionHandler: InboxMailActionHandling {
    private let store: SQLiteMailStore
    private let readGeneration: @Sendable (MessageID, AccountID) -> Int64?
    private let underlying: any InboxMailActionHandling
    private let node: any InboxMailActionHandling

    init(
        store: SQLiteMailStore,
        readGeneration: @escaping @Sendable (MessageID, AccountID) -> Int64?,
        underlying: any InboxMailActionHandling,
        nodeMail: (any DeviceNodeMailBridging)? = nil,
        nodeMailWriter: any NodeHostMailWriting
    ) {
        self.store = store
        self.readGeneration = readGeneration
        self.underlying = underlying
        node = DeviceNodeInboxMailActionHandler(bridge: nodeMail, store: store, writer: nodeMailWriter)
    }

    public func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        try await perform(action, messageID: messageID, shownIn: nil)
    }

    public func perform(
        _ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?
    ) async throws -> InboxMailActionResult {
        let owner = try store.membership(for: messageID).accountID
        // No list showed it, or its account wasn't Direct when one did: nothing to act against.
        guard let expected = readGeneration(messageID, owner) else {
            ownerBoundActionLogger.notice("Refused \(action.diagnosticLabel, privacy: .public): no list read this message's account at a generation")
            throw NodeMailModeStoreError.generationConflict
        }
        do {
            try DeviceMailScope.requireCurrentOwner(owner, expected: expected, in: store)
        } catch {
            let source = try? store.mailSource(accountID: owner)
            let kind = source.map { "\($0.kind)" } ?? "unreadable"
            let mode = source?.mode.map { "\($0)" } ?? "none"
            let current = source.map { String($0.generation) } ?? "unknown"
            ownerBoundActionLogger.notice("Refused \(action.diagnosticLabel, privacy: .public): its source check failed (read at \(expected, privacy: .public), now \(current, privacy: .public) \(kind, privacy: .public)/\(mode, privacy: .public))")
            throw error
        }
        if DeviceMailScope.isNodeOwner(owner, in: store) {
            return try await node.perform(action, messageID: messageID, shownIn: mailboxPath)
        }
        return try await underlying.perform(action, messageID: messageID, shownIn: mailboxPath)
    }

    /// A person's action goes to the owner's core as a `PerformAction` whichever its source (the core routes a Sync
    /// Node account's change to the Node, a Direct one's to the provider), carrying the generation the list read the
    /// message's account at: the core refuses it, nothing run, when the account's source moved on since (#75), in the
    /// same decision that routes it. A message no list read at a generation is refused here.
    public func personActionSource(_ messageID: MessageID) throws -> PersonActionSource? {
        let owner = try store.membership(for: messageID).accountID
        guard let expected = readGeneration(messageID, owner) else {
            ownerBoundActionLogger.notice("Refused a person's action: no list read this message's account at a generation")
            throw NodeMailModeStoreError.generationConflict
        }
        return PersonActionSource(accountID: owner.rawValue, generation: expected)
    }

    /// The owner's core, for the undo ledger; nil without a store-first underlying handler.
    public var intents: (any MailIntentTransport)? { underlying.intents }
}

/// A Sync Node account's message actions on the device: each goes to the Node through the
/// device's journal. The Node offers no erase, so Delete Permanently is refused.
///
/// Read and unread show at once, as a Direct account's do: the message's read state and its
/// seen intent are written before the change leaves (the mirror never overwrites a pending
/// seen intent), and a refusal puts the provider's state back. A change that may have taken
/// effect, or still waits for the Node, keeps what the user chose.
struct DeviceNodeInboxMailActionHandler: InboxMailActionHandling {
    static var unavailableMessage: String { "This account syncs through \(NodeWording.current.yourName), which isn't connected on this device." }
    let bridge: (any DeviceNodeMailBridging)?
    /// Where a read or unread change is shown before the Node answers; nil shows nothing
    /// until the mirror brings it.
    var store: SQLiteMailStore?
    /// Where the seen intent is recorded and withdrawn (the moved tables, P4-f1/P4-f1b): the core's
    /// writer, or `RefusingNodeHostMailWriter` without one (R4-F4: never the store's own).
    var writer: any NodeHostMailWriting

    init(bridge: (any DeviceNodeMailBridging)?, store: SQLiteMailStore? = nil, writer: any NodeHostMailWriting) {
        self.bridge = bridge
        self.store = store
        self.writer = writer
    }

    private static let localUser = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        let kind: MailIntentKind
        var folder: String?
        switch action {
        case .markRead: kind = .markRead
        case .markUnread: kind = .markUnread
        case .archive: kind = .archive
        case .delete: kind = .delete
        case .flag: kind = .flag
        case .unflag: kind = .unflag
        case .move(let destination), .markAsJunk(let destination), .markNotJunk(let destination):
            kind = .move
            folder = destination
        case .deletePermanently:
            throw PlainpostError.validationFailed(NodeAuthorityInboxMailActionHandler.noPermanentDeleteMessage)
        }
        guard let bridge else { throw PlainpostError.validationFailed(Self.unavailableMessage) }
        let seen: Bool? = kind == .markRead ? true : kind == .markUnread ? false : nil
        let outcome: DeviceNodeMailOutcome
        if let seen, store != nil {
            // The read state and seen intent are moved tables: the writer's (the core on the phone).
            try writer.recordDesiredSeen(messageID: messageID, seen: seen, actor: Self.localUser)
            do {
                // Its own task: leaving the message (which cancels the open) never cancels a
                // change already on its way to the Node.
                outcome = try await Task { try await bridge.perform(kind, messageID: messageID, folder: folder) }.value
            } catch {
                _ = try? writer.withdrawSeenIntent(messageID: messageID, desiredSeen: seen)
                throw error
            }
            if case .failed = outcome { _ = try? writer.withdrawSeenIntent(messageID: messageID, desiredSeen: seen) }
        } else {
            outcome = try await bridge.perform(kind, messageID: messageID, folder: folder)
        }
        if case let .failed(message) = outcome {
            ownerBoundActionLogger.notice("\(NodeWording.current.yourNameCapitalized, privacy: .public) refused \(action.diagnosticLabel, privacy: .public)")
            throw PlainpostError.validationFailed(Self.outdatedNodeMessage(message, kind: kind))
        }
        return InboxMailActionResult(
            messageID: messageID, action: action,
            seen: action == .markRead ? true : action == .markUnread ? false : nil,
            mailboxPath: action == .archive ? "Archive" : folder,
            deleted: action == .delete
        )
    }

    /// An older Sync Node answers a flag or move it doesn't know as an invalid request; say
    /// what to do about it rather than the generic refusal.
    static func outdatedNodeMessage(_ message: String, kind: MailIntentKind) -> String {
        guard [.flag, .unflag, .move].contains(kind), message == MailIntentRouterRefusal.genericMessage else { return message }
        // Plainpost Sync always moves and flags: its refusal is a real one, said as it is.
        if NodeWording.current.isHosted { return message }
        return kind == .move ? "Update your server to move messages." : "Update your server to flag messages."
    }
}
