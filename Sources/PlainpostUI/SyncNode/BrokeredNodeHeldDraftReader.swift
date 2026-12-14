import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostNodeTransport

/// Reads a held draft through the broker's app path, on iPhone and Mac, like
/// `BrokeredNodeBulkMailJobs`. A fallback account is refused before anything is sent.
public final class BrokeredNodeHeldDraftReader: NodeHeldDraftReading, @unchecked Sendable {
    private let sources: @Sendable () -> [AccountMailSource]
    private let sender: any NodeSessionRequestSending
    /// The app's sender to the Node an account's source names (#76); nil, or none for that Node: `sender`.
    private let senderForNode: (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)?

    public init(
        sources: @escaping @Sendable () -> [AccountMailSource], sender: any NodeSessionRequestSending,
        senderForNode: (@Sendable (_ nodeID: String) -> (any NodeSessionRequestSending)?)? = nil
    ) {
        self.sources = sources
        self.sender = sender
        self.senderForNode = senderForNode
    }

    public func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft {
        guard let source = sources().first(where: { $0.accountID == accountID }), source.kind == .nodeBacked,
              let logicalText = source.logicalMailboxID else { throw NodeSchedulingError.notNodeBacked }
        guard source.mode != .fallback else { throw NodeSchedulingError.nodeUnreachable }
        let logical: LogicalMailboxID
        do { logical = try NodeSyncCodec.decodeLogicalMailboxID(logicalText) } catch { throw NodeSchedulingError.invalid }
        do {
            let routed = source.nodeID.flatMap { senderForNode?($0) } ?? sender
            let held = try await NodeSyncClient(sender: routed).heldDraft(id: draftID.rawValue, logicalMailboxID: logical)
            guard held.draftID == draftID.rawValue else { throw NodeSchedulingError.invalid }
            return NodeHeldDraft(draftID: draftID, revision: held.revision, rfc5322: held.rfc5322, bcc: held.bcc, bodyMarkdown: held.bodyMarkdown)
        } catch NodeSyncClientError.notFound {
            throw NodeSchedulingError.rejected
        } catch let error as NodeSchedulingError {
            throw error
        } catch is CancellationError {
            throw CancellationError()
        } catch NodeSyncClientError.cancelled {
            throw CancellationError()
        } catch NodeSyncClientError.invalidResponse {
            // The Node answered, but not with a held draft this app understands.
            throw NodeSchedulingError.invalid
        } catch is NodeSyncError {
            throw NodeSchedulingError.invalid
        } catch {
            if Task.isCancelled { throw CancellationError() }
            throw NodeSchedulingError.nodeUnreachable
        }
    }
}
