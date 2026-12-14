import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostUI

/// A store-only inbox action handler for tests (moved from PlainpostUI: production composes
/// `IOSDirectInboxActionHandler` or the service adapter, both on the mail core). It changes the
/// seeding store as a confirmed server change would.
public protocol InboxMailActionStore: MessageRepository, MessageMetadataRepository {}

extension InMemoryMailStore: InboxMailActionStore {}
extension SQLiteMailStore: InboxMailActionStore {}

public final class InboxMailActionService<Store: InboxMailActionStore>: InboxMailActionHandling, @unchecked Sendable {
    private let store: Store
    private let actor: Actor
    private let archiveMailbox: String
    private let trashMailbox: String

    public init(
        store: Store,
        actor: Actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser),
        archiveMailbox: String = "Archive",
        trashMailbox: String = "Trash"
    ) {
        self.store = store
        self.actor = actor
        self.archiveMailbox = archiveMailbox
        self.trashMailbox = trashMailbox
    }

    public func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {

        switch action {
        case .flag, .unflag:
            return InboxMailActionResult(messageID: messageID, action: action)
        case .move(let destination), .markAsJunk(let destination), .markNotJunk(let destination):
            let message = try store.moveMessage(messageID, toMailboxPath: destination, actor: actor)
            return InboxMailActionResult(messageID: message.id, action: action, mailboxPath: message.mailboxPath)
        case .markRead:
            let message = try store.markSeen(messageID, seen: true, actor: actor)
            return InboxMailActionResult(messageID: message.id, action: action, seen: message.isSeen)
        case .markUnread:
            let message = try store.markSeen(messageID, seen: false, actor: actor)
            return InboxMailActionResult(messageID: message.id, action: action, seen: message.isSeen)
        case .archive:
            let message = try store.moveMessage(messageID, toMailboxPath: archiveMailbox, actor: actor)
            return InboxMailActionResult(
                messageID: message.id,
                action: action,
                mailboxPath: message.mailboxPath,
                deleted: message.isDeleted
            )
        case .delete:
            let message = try store.moveMessage(messageID, toMailboxPath: trashMailbox, actor: actor)
            return InboxMailActionResult(
                messageID: message.id, action: action, mailboxPath: message.mailboxPath,
                deleted: message.isDeleted, deleteOutcome: .movedToTrash
            )
        case .deletePermanently:
            let message = try store.markDeleted(messageID, deleted: true, actor: actor)
            return InboxMailActionResult(
                messageID: message.id, action: action, deleted: message.isDeleted, deleteOutcome: .deletedPermanently
            )
        }
    }

}
