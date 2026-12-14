import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostOperationRuntime
import PlainpostProtocolTypes
import PlainpostUI

/// The phone's Direct send: the mail core's (P4-f1). Without the core there is no mail engine,
/// and a send fails before anything leaves ("Mail can't start").
public struct IOSDirectComposerSender: DirectComposerSending {
    private let coreMail: IOSCoreMailEngine?
    private let store: SQLiteMailStore

    public init(store: SQLiteMailStore, coreMail: IOSCoreMailEngine?) {
        self.store = store
        self.coreMail = coreMail
    }

    public func send(draft: Draft) async throws -> DirectComposerSendResult {
        guard let coreMail else { throw LocalOperationRuntime.mailRunsInCore }
        return try await Self.sendInCore(coreMail.core, draft: draft, store: store, fallback: false)
    }

    /// The send through the core (P4-f1): the draft as the user sent it is saved there
    /// (`SaveDraft`), then sent (`SendDraft`: the DirectSendIntent states, SMTP or Graph, the Sent
    /// copy). The Undo window already passed (client side). The core's refusals become the errors
    /// the composer's snackbar reads: a send that may have gone out is uncertain.
    static func sendInCore(_ core: PlainpostCore, draft: Draft, store: SQLiteMailStore, fallback: Bool) async throws -> DirectComposerSendResult {
        let sent = try await CoreDirectMail.send(core, draft: draft, store: store, fallback: fallback)
        return DirectComposerSendResult(messageID: sent.messageID, remoteSentCopyAppended: sent.remoteSentCopyAppended)
    }
}
