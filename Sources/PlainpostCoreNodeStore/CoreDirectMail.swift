import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// A device's own provider writes on its writer core (P4-f1 on the iPhone, P4-f2 on the Mac
/// service): one inbox action (`MailboxAction`) and one send (`SaveDraft` + `SendDraft`), shared by
/// both apps' Direct paths and their Sync Node fallback routes.
public enum CoreDirectMail {
    /// The action as the core's `MailboxAction`: the owner's source fenced at its current
    /// generation, the copy in `shownIn` acted on (with `shownUID`, that UID's copy there:
    /// `actionMembership(shownIn:uid:)`, so a flag lands on the copy shown among duplicate UIDs and
    /// a copy that's gone is refused), read and unread answered once written locally (the core
    /// pushes the flag), the rest once the server confirmed.
    public static func mailboxAction(
        _ core: PlainpostCore, store: SQLiteMailStore, accountID: AccountID, messageID: MessageID,
        action: CoreAPIV1.MailboxActionAction, destination: String? = nil, shownIn mailboxPath: String? = nil,
        shownUID: Int? = nil
    ) async throws -> CoreAPIV1.MailboxActionResult {
        try store.requireDirectSyncSource(accountID: accountID)
        let generation = try store.mailSource(accountID: accountID).generation
        return try await core.mailboxAction(.init(
            accountID: accountID.rawValue, messageID: messageID.rawValue, action: action,
            destination: destination, shownIn: mailboxPath, shownUID: shownUID, expectedSourceGeneration: Int(generation)))
    }

    /// The send through the core: the draft as the user sent it is saved there (`SaveDraft`), then
    /// sent (`SendDraft`: the DirectSendIntent states, SMTP or Graph, the Sent copy). The Undo
    /// window already passed (client side). The core's refusals become the errors the composer's
    /// snackbar reads: a send that may have gone out is uncertain.
    ///
    /// - Parameters:
    ///   - fallback: a Sync Node account in fallback (its source isn't Direct).
    ///   - expectedHash: send only the stored draft with this content hash (the Mac's
    ///     `deliverDirectDraft`, whose draft is already stored); nil saves `draft` first.
    public static func send(
        _ core: PlainpostCore, draft: Draft, store: SQLiteMailStore, fallback: Bool, expectedHash: String? = nil
    ) async throws -> CoreAPIV1.DraftSent {
        if !fallback {
            try store.requireDirectMailSource(accountID: draft.accountID)
        }
        let sentMailbox = store.accounts.first { $0.id == draft.accountID }?.sentMailbox
        do {
            let hash: String
            if let expectedHash {
                guard draft.contentHash == expectedHash else { throw DraftOptimisticUpdateError.conflict }
                hash = expectedHash
            } else {
                hash = try core.saveDraft(draft, expectedHash: nil)
            }
            return try await core.sendDraft(.init(
                draftID: draft.id.rawValue, expectedHash: hash, accountID: draft.accountID.rawValue,
                sentMailbox: sentMailbox?.isEmpty == false ? sentMailbox : nil))
        } catch PlainpostCore.CoreError.failed(let code, let message) {
            throw sendError(code: code, message: message)
        }
    }

    /// A send refusal as the error the composer and the service's callers read.
    public static func sendError(code: CoreAPIV1.CoreErrorCode, message: String) -> any Error {
        switch code {
        case .sendUncertain, .sentNotRecorded, .alreadySubmitted: DirectSendIntentError.alreadySubmitted(.uncertain)
        case .draftConflict: DraftOptimisticUpdateError.conflict
        case .mailRefused: PlainpostError.validationFailed(message)
        // STO-5: nothing was sent; the store is damaged and the app offers Reset Mail Storage.
        case .storeCorrupt: MailStorageDamaged(detail: message)
        default: PlainpostCore.CoreError.failed(code: code, message: message)
        }
    }
}
