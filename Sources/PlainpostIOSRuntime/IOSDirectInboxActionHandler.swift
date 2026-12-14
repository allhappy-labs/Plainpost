import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostOperationRuntime
import PlainpostUI

/// The phone's inbox actions: the mail core's `MailboxAction` (P4-f1). Without the core there is
/// no mail engine, and an action fails before any change ("Mail can't start"). A person's actions from the shells go
/// to the same core as `PerformAction`s through `intents` (agent-actions slice 9).
public struct IOSDirectInboxActionHandler: InboxMailActionHandling {
    private let coreMail: IOSCoreMailEngine?
    private let store: SQLiteMailStore

    public init(store: SQLiteMailStore, coreMail: IOSCoreMailEngine?) {
        self.coreMail = coreMail
        self.store = store
    }

    public func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        try await perform(action, messageID: messageID, shownIn: nil)
    }

    public func perform(
        _ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?
    ) async throws -> InboxMailActionResult {
        guard let coreMail else { throw LocalOperationRuntime.mailRunsInCore }
        return try await performInCore(coreMail, action, messageID: messageID, shownIn: mailboxPath)
    }

    /// A person's actions from the shells go to this core as `PerformAction`s (agent-actions slice 9); `perform` is
    /// what calls the handler itself (Auto Done, Delete Permanently).
    public var intents: (any MailIntentTransport)? { IOSCoreMailIntentTransport(core: coreMail?.core) }
}

/// The phone's in-process writer core as the undo ledger's transport: writes and reads on the same core.
public struct IOSCoreMailIntentTransport: MailIntentTransport {
    let core: PlainpostCore?

    public init(core: PlainpostCore?) { self.core = core }

    public func submit(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.Result {
        guard let core else { throw LocalOperationRuntime.mailRunsInCore }
        do {
            return try await core.coreSubmit(request)
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            throw MailCoreRefusal(code: code, message: message)
        }
    }

    public func read(_ request: CoreAPIV1.Request) throws -> CoreAPIV1.Result {
        guard let core else { throw LocalOperationRuntime.mailRunsInCore }
        do {
            return try core.coreCall(request)
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            throw MailCoreRefusal(code: code, message: message)
        }
    }
}

extension IOSDirectInboxActionHandler {
    /// The action as the core's `MailboxAction`: the owner's Direct source fenced at its current
    /// generation, the copy in `shownIn` acted on, read and unread answered once written locally
    /// (the core pushes the flag), the rest once the server confirmed.
    private func performInCore(
        _ engine: IOSCoreMailEngine, _ action: InboxMailAction, messageID: MessageID, shownIn mailboxPath: String?
    ) async throws -> InboxMailActionResult {
        guard let accountID = store.accountID(forMessageID: messageID) else {
            throw PlainpostError.notFound("Message not found.")
        }
        let coreAction: CoreAPIV1.MailboxActionAction
        var destination: String?
        switch action {
        case .markRead: coreAction = .markRead
        case .markUnread: coreAction = .markUnread
        case .archive: coreAction = .archive
        case .delete: coreAction = .delete
        case .deletePermanently: coreAction = .deletePermanently
        case .flag: coreAction = .flag
        case .unflag: coreAction = .unflag
        case .move(let path): coreAction = .move; destination = path
        case .markAsJunk(let path): coreAction = .markAsJunk; destination = path
        case .markNotJunk(let path): coreAction = .markNotJunk; destination = path
        }
        let result = try await CoreDirectMail.mailboxAction(
            engine.core, store: store, accountID: accountID, messageID: messageID,
            action: coreAction, destination: destination, shownIn: mailboxPath)
        let moves = action.moveDestination != nil
        return InboxMailActionResult(
            messageID: MessageID(result.messageID),
            action: action,
            seen: action == .markRead || action == .markUnread ? (result.seen ?? (action == .markRead)) : nil,
            mailboxPath: action == .archive || moves || (action == .delete && !result.deleted) ? result.mailboxPath : nil,
            deleted: result.deleted,
            deleteOutcome: result.deleteOutcome.flatMap { DeleteOutcome(rawValue: $0.rawValue) },
            alreadyArchived: result.alreadyArchived
        )
    }
}
