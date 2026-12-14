import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

extension CoreMailStoreWriter {
    /// `RequestSend` (P4-d3): the pending request `SendRequestPolicy` makes, written by the core
    /// with `requestSend`'s refusals. Answers its ID; the caller reads it back and writes the audit.
    public func requestSend(draftID: DraftID, actor: Actor, reason: String?) throws -> SendRequestID {
        do {
            return SendRequestID(try core.requestSend(draftID: draftID, actor: actor, reason: reason).request.id)
        } catch {
            throw Self.storeError(error)
        }
    }
}
