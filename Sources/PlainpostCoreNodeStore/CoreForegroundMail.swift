import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC

/// The Mac's foreground mail operations for a Direct account on a writer core, answered as the service's
/// `PlainpostForegroundOperation` results (P4-f2): the user's refresh (`SyncNow`/`HistoricalSync`), the inbox
/// actions (`MailboxAction`), the composer's send (`SendDraft`), a draft's server copy (`SyncDraftToServer`) and an
/// approval's decision (`DeliverApprovedSend`/`DenySend`). One mapping for the service and the seeded Debug app's
/// in-process stand-in, so the seeded app runs its mail exactly as the service does.
///
/// Callers decide the route first: a Node-backed account's operations, and a Node-mode account's sync, stay theirs.
public enum CoreForegroundMail {
    /// The inbox action a foreground operation asks for, with its payload; nil for any other operation.
    public static func mailboxAction(
        for operation: PlainpostForegroundOperation
    ) -> (action: CoreAPIV1.MailboxActionAction, payload: PlainpostMailActionPayload)? {
        // The service operation that is left: the apps' erase (agent-actions slice 8, section 16).
        switch operation {
        case .delete(let payload) where payload.permanent: (.deletePermanently, payload)
        default: nil
        }
    }

    /// One inbox action on the core: the core resolves the account's Archive and Trash, acts on every duplicate
    /// copy and writes the store itself. The copy shown is named by its mailbox (the core picks that mailbox's
    /// copy, or with `shownUID` that UID's copy there); a move's destination is `destination`, every other
    /// action's is the core's.
    public static func mailAction(
        _ core: PlainpostCore, store: SQLiteMailStore, action: CoreAPIV1.MailboxActionAction,
        messageID: MessageID, destination: String?, shownIn shownMailbox: String?, shownUID: Int? = nil
    ) async throws -> PlainpostMailActionSemanticResult {
        guard let accountID = store.accountID(forMessageID: messageID) else {
            throw PlainpostError.notFound("Message not found.")
        }
        if action == .move, destination == nil { throw PlainpostServiceClientError.invalidRequest }
        let result = try await CoreDirectMail.mailboxAction(
            core, store: store, accountID: accountID, messageID: messageID,
            action: action, destination: action == .move ? destination : nil, shownIn: shownMailbox, shownUID: shownUID)
        let isSeenAction = action == .markRead || action == .markUnread
        let isDelete = action == .delete || action == .deletePermanently
        return PlainpostMailActionSemanticResult(
            messageID: result.messageID,
            seen: isSeenAction ? (result.seen ?? (action == .markRead)) : nil,
            // A Delete that left the message in Trash reports where it is.
            mailboxPath: action == .archive || (isDelete && !result.deleted) ? result.mailboxPath : nil,
            isDeleted: result.deleted,
            deleteOutcome: result.deleteOutcome.flatMap { DeleteOutcome(rawValue: $0.rawValue) }
        )
    }

    /// The payload's action (`mailboxAction(for:)`) on the core.
    public static func mailAction(
        _ core: PlainpostCore, store: SQLiteMailStore, action: CoreAPIV1.MailboxActionAction,
        payload: PlainpostMailActionPayload
    ) async throws -> PlainpostMailActionSemanticResult {
        try await mailAction(
            core, store: store, action: action, messageID: MessageID(payload.messageID),
            destination: payload.archiveMailbox, shownIn: payload.sourceMailbox, shownUID: payload.sourceUID)
    }

    /// The composer's send of a stored draft at the hash it sent (`SendDraft`).
    public static func deliverStoredDraft(
        _ core: PlainpostCore, store: SQLiteMailStore, payload: PlainpostDirectDraftDeliveryPayload, draft stored: Draft? = nil
    ) async throws -> PlainpostDirectDraftDeliverySemanticResult {
        let draft = try stored ?? store.draft(id: DraftID(payload.draftID))
        let sent = try await CoreDirectMail.send(
            core, draft: draft, store: store, fallback: false, expectedHash: payload.expectedHash)
        return PlainpostDirectDraftDeliverySemanticResult(
            messageID: sent.messageID, remoteSentCopyAppended: sent.remoteSentCopyAppended)
    }

    /// A draft's copy in the server's drafts mailbox (`SyncDraftToServer`: the APPEND and its record, which erases
    /// the copy a resave replaces).
    public static func syncDraftToServer(
        _ core: PlainpostCore, draftID: DraftID, mailbox: String
    ) async throws -> PlainpostDraftSyncResult {
        let synced = try await core.syncDraftToServer(draftID, mailbox: mailbox)
        return PlainpostDraftSyncResult(draftID: synced.draftID, mailbox: synced.mailbox, serverDraftUID: synced.serverDraftUID)
    }

    /// Whether a send request's decision runs in the core: a draft of an account that isn't Node-backed (an
    /// unreadable request keeps the caller's other path, which refuses it).
    public static func approvalRunsInCore(_ requestID: SendRequestID, store: SQLiteMailStore) -> Bool {
        guard let request = try? store.sendRequest(id: requestID),
              let draft = try? store.draft(id: request.draftID),
              let source = try? store.mailSource(accountID: draft.accountID) else { return false }
        return source.kind != .nodeBacked
    }

    /// An approval (`DeliverApprovedSend`), through the store's core writer, to the account's Sent mailbox.
    public static func approve(store: SQLiteMailStore, input: PlainpostApprovalDecisionInput) async throws {
        let draft = try store.draft(id: try store.sendRequest(id: input.requestID).draftID)
        let sentMailbox = store.accounts.first { $0.id == draft.accountID }?.sentMailbox
        guard let writer = store.coreMailWriter else { throw PlainpostServiceClientError.serviceUnavailable }
        _ = try await writer.deliverApprovedSend(requestID: input.requestID, actorID: input.actorID, sentMailbox: sentMailbox)
    }

    /// A denial (`DenySend`: the store routes it to the core), without a job.
    public static func deny(store: SQLiteMailStore, input: PlainpostApprovalDecisionInput) throws {
        _ = try store.updateSendRequest(id: input.requestID, status: .denied, approvedBy: input.actorID, approvedDraftHash: nil)
    }

    /// The user's refresh (`SyncNow`) or the account's whole history (`HistoricalSync`). A Node-mode account's mail
    /// comes through the Node mirror, so it answers at once. The core reports no counts: the list follows the
    /// change log.
    public static func sync(
        _ engine: CoreMailEngine, store: SQLiteMailStore, input: PlainpostInboxSyncInput
    ) async throws -> PlainpostInboxSyncResult {
        if try store.mailSource(accountID: input.accountID).runsDirectSync {
            if input.scope == .completeHistory {
                try await engine.historicalSync(accountID: input.accountID)
            } else {
                try await engine.syncNow(accountID: input.accountID, background: false)
            }
        }
        return syncResult(accountID: input.accountID, scope: input.scope)
    }

    /// A core sync's answer: no counts and no job.
    public static func syncResult(accountID: AccountID, scope: PlainpostSyncScope) -> PlainpostInboxSyncResult {
        PlainpostInboxSyncResult(
            accountID: accountID, syncedMessageCount: 0,
            source: scope == .completeHistory ? .historicalBackfill : .incremental, jobID: ""
        )
    }
}
