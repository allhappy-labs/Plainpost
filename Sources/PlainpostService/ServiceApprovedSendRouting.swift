import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostProtocolTypes
import PlainpostServiceIPC
import PlainpostDB
import PlainpostNodeMailMode
import PlainpostOperationRuntime

/// Approved sends (agent approvals and browser replies) of Node-backed accounts go through the core's intent router
/// (P6-h2; phase 6 plan, decision 5: a thin Swift handoff), like the user's own sends: to the Node, or Direct to the
/// provider in fallback.
///
/// - The claim stays here: `ApprovalPolicy`'s validation, the core claim (`pending`/`approved` → `sending`, which also
///   records a fresh operation ID on it, `deliveryOperationID`) and its audit row. A retried job or a lease-recovered
///   one finds that approval's intent and never sends twice.
/// - Then `ApprovedSendRoute`: the core sends the approved content under the request's operation ID. A request already
///   `sending` without an operation ID was claimed by an attempt that did not route: the core marks it
///   `deliveryUncertain`. A terminal outcome is written to the request at once; a queued or admitted send leaves it
///   `sending`, and the core's reconciler (after each supervisor tick, `approvedDelivery`) moves it when the intent
///   settles.
enum ServiceApprovedSendRouting {
    static let sendInProgressMessage = "This message is already being sent. Check Sent before sending it again."

    static func handoff(
        store: SQLiteMailStore, route: @escaping @Sendable (SendRequestID) async throws -> Void
    ) -> NodeModeApprovedSendHandoff {
        { work in
            let request = try store.sendRequest(id: work.requestID)
            let draft = try store.draft(id: request.draftID)
            let actor = Actor(id: work.actorID, kind: .user, displayName: "Authenticated Local User", permissions: .guiUser)
            switch request.status {
            case .pending, .approved:
                // A new approval: validated by the claim, with its own intent.
                _ = try store.claimSendRequestForDelivery(
                    id: request.id, currentDraftHash: draft.contentHash, actor: actor,
                    deliveryOperationID: UUID().uuidString.lowercased()
                )
            case .sending:
                // This approval's claim (a retried or lease-recovered job), or one that did not route: the core
                // tells them apart.
                break
            case .sent, .deliveryUncertain, .denied, .failed, .cancelled, .expired:
                return
            }
            do {
                try await route(request.id)
            } catch PlainpostCore.CoreError.failed(code: .alreadySubmitted, message: _) {
                throw PlainpostError.validationFailed(sendInProgressMessage)
            }
        }
    }

    /// `ApprovedSendRoute` for a claimed request on the service's writer core (`transport`): the request's status
    /// afterwards.
    @discardableResult
    static func route(transport: any CoreNodeClientTransport, request: SendRequestID) async throws -> String {
        let result = try await transport.submit(.approvedSendRoute(.init(sendRequestID: request.rawValue)))
        guard case .approvedSendRouteResult(let routed) = result else { throw PlainpostServiceClientError.operationFailed }
        return routed.requestStatus
    }
}
