import Foundation

/// What a Delete did. Erasing needs an explicit request (`permanent`); a plain
/// Delete only ever moves a message to Trash, or leaves one already there alone.
public enum DeleteOutcome: String, Codable, Equatable, Sendable {
    case movedToTrash = "moved_to_trash"
    case alreadyInTrash = "already_in_trash"
    case deletedPermanently = "deleted_permanently"

    /// What to tell the user or an agent.
    public var summary: String {
        switch self {
        case .movedToTrash: "Moved to Trash."
        case .alreadyInTrash: "Already in Trash. Nothing was changed."
        case .deletedPermanently: "Deleted permanently."
        }
    }
}

/// A refusal of an archive or delete that stays nameable across XPC (as an
/// `operationFailed` detail), so the Mac app, CLI and MCP can say why.
public enum MailActionRefusal: Int, Sendable, CaseIterable {
    case noTrash = 1
    case permanentOutsideTrash = 2
    case copyNotInMailbox = 3
    case noPermanentDeleteWithSyncNode = 4
    case noSourceMailboxWithSyncNode = 5
    /// A send a hosted Sync Node refused for its recipient cap (`SendingLimitRefusal`).
    case sendingLimitReached = 6
    /// A Microsoft account with SMTP AUTH off sent a message too large for Graph (the core's Graph send).
    case microsoftSMTPDisabledMessageTooLarge = 7
    /// The kinds of `MailActionFailure` (the error behind it was logged where it happened).
    case listOutOfDate = 8
    case accountSourceChanged = 9
    case offline = 10
    case nodeUnreachable = 11
    case nodeFailed = 12
    case serverUnreachable = 13
    case serverFailed = 14
    case timedOut = 15
    case signInNeeded = 16
    case mayHaveGoneThrough = 17
    case storageUnavailable = 18
    case tooLargeToLoad = 19

    public var message: String {
        switch self {
        case .noTrash: TrashDelete.noTrashMessage
        case .permanentOutsideTrash: TrashDelete.permanentOutsideTrashMessage
        case .copyNotInMailbox: "This message is no longer in that mailbox. Refresh, then try again."
        case .noPermanentDeleteWithSyncNode: "Delete Permanently isn't available while \(PlainpostNodeWording.process.theName) handles this account."
        case .noSourceMailboxWithSyncNode:
            "A source mailbox can't be chosen while \(PlainpostNodeWording.process.theName) handles this account. Leave it out; \(PlainpostNodeWording.process.theName) picks the copy."
        case .sendingLimitReached: SendingLimitRefusal.sendingMessage
        case .microsoftSMTPDisabledMessageTooLarge:
            "Your Microsoft account doesn't allow sending from mail apps over SMTP, and this message is too large to send another way. Remove an attachment and try again."
        case .listOutOfDate: MailActionFailureKind.listOutOfDate.message
        case .accountSourceChanged: MailActionFailureKind.accountSourceChanged.message
        case .offline: MailActionFailureKind.offline.message
        case .nodeUnreachable: MailActionFailureKind.nodeUnreachable.message
        case .nodeFailed: MailActionFailureKind.nodeFailed.message
        case .serverUnreachable: MailActionFailureKind.serverUnreachable.message
        case .serverFailed: MailActionFailureKind.serverFailed.message
        case .timedOut: MailActionFailureKind.timedOut.message
        case .signInNeeded: MailActionFailureKind.signInNeeded.message
        case .mayHaveGoneThrough: MailActionFailureKind.mayHaveGoneThrough.message
        case .storageUnavailable: MailActionFailureKind.storageUnavailable.message
        case .tooLargeToLoad: MailActionFailureKind.tooLargeToLoad.message
        }
    }

    /// The refusal a service-side validation message stands for, if any.
    public init?(message: String) {
        if message.hasPrefix("This message is no longer in ") {
            self = .copyNotInMailbox
            return
        }
        guard let match = Self.allCases.first(where: { $0.message == message }) else { return nil }
        self = match
    }
}

/// Delete's provider step, shared by every direct path (the device and Mac
/// runtime, and the Mac's fallback for a Node-backed account):
/// - plain Delete outside Trash: move to the account's Trash;
/// - plain Delete in Trash: nothing (already in Trash);
/// - permanent Delete in Trash: erase that one UID;
/// - permanent Delete outside Trash, or no Trash at all: refuse before any change.
public enum TrashDelete {
    public static let noTrashMessage = "This account has no Trash mailbox, so the message wasn't deleted."
    public static let permanentOutsideTrashMessage = "Only a message in Trash can be deleted permanently."
    /// The `plainpost` CLI and its MCP tools never erase (issue #19): erasing is the app's alone.
    public static let agentEraseRefusedMessage =
        "Plainpost's command line and MCP tools never erase mail. Delete moves a message to Trash; erase it in the Plainpost app."

    /// The provider-side result of a Delete.
    public enum Step: Equatable, Sendable {
        case moved(IMAPMoveResult)
        case alreadyInTrash
        case erased

        public var outcome: DeleteOutcome {
            switch self {
            case .moved: .movedToTrash
            case .alreadyInTrash: .alreadyInTrash
            case .erased: .deletedPermanently
            }
        }
    }

    /// Whether `mailboxPath` is Trash by the account's cached folder list
    /// (its special-use) or by the shared Trash rules.
    public static func isInTrash(_ mailboxPath: String, cachedMailboxes: [Mailbox]) -> Bool {
        let specialUse = cachedMailboxes.first { $0.path == mailboxPath }?.specialUse
        return TrashMailbox.isTrash(path: mailboxPath, specialUse: specialUse, accountMailboxes: cachedMailboxes)
            || TrashMailbox.path(in: cachedMailboxes) == mailboxPath
    }

    /// Answers without the server when the cached folder list already settles
    /// it: a plain Delete of a message in Trash does nothing. Nil means the
    /// server step is needed.
    public static func precheck(sourceMailbox: String, cachedMailboxes: [Mailbox], permanent: Bool) -> Step? {
        !permanent && isInTrash(sourceMailbox, cachedMailboxes: cachedMailboxes) ? .alreadyInTrash : nil
    }
}
