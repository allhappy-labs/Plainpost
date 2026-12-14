import Foundation
import PlainpostCore

// The Direct mail action and send results the Node fallback route and the service still name; the
// Swift action and delivery services that made them are gone (P4-g): the core acts and sends.

public enum DirectMailboxAction: Sendable, Equatable {
    case markRead
    case markUnread
    /// Sets or clears \\Flagged on the copy acted on.
    case flag
    case unflag
    /// Moves the copy acted on to `to`, one of the account's folders (its path).
    case move(to: String)
    case archive
    /// Moves the message to Trash; a message already in Trash is left alone.
    case delete
    /// Erases a message that is in Trash. Only an explicit "Delete
    /// Permanently" request asks for this; outside Trash it is refused.
    case deletePermanently
}

public struct LocalDraftDeliveryResult: Equatable, Sendable {
    public let messageID: String
    public let remoteSentCopyAppended: Bool

    public init(messageID: String, remoteSentCopyAppended: Bool) {
        self.messageID = messageID
        self.remoteSentCopyAppended = remoteSentCopyAppended
    }
}
