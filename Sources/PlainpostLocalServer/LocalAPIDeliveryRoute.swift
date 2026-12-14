import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostLocalAPI
import PlainpostOperationRuntime
import PlainpostOperations

public struct LocalAPISendParameters: Codable, Sendable {
    public let draftID: String
    public let expectedHash: String
    public let idempotencyKey: String

    public init(draftID: String, expectedHash: String, idempotencyKey: String) {
        self.draftID = draftID
        self.expectedHash = expectedHash
        self.idempotencyKey = idempotencyKey
    }
}

public enum LocalAPIDeliveryState: String, Codable, Equatable, Sendable {
    case sent
    case failed
    case deliveryUncertain
    /// A Node-backed account's reply was queued for the Sync Node (or
    /// admitted and unfinished): not sent yet, and never resent.
    case waitingForNode

    /// The state of a finished approved-delivery job: a job that routed the
    /// send through the mail-intent journal completes while the send request
    /// may still be `sending` (queued) or later settle.
    public static func completedDelivery(requestStatus: SendRequestStatus) -> LocalAPIDeliveryState {
        switch requestStatus {
        case .sent: .sent
        case .failed, .cancelled, .denied, .expired: .failed
        case .deliveryUncertain: .deliveryUncertain
        case .sending, .approved, .pending: .waitingForNode
        }
    }

    /// A finished approved-delivery job whose send request didn't read: never
    /// `sent`, since the job finishing doesn't say the reply went. A Sync Node
    /// account's answers waiting (its caller reads the request again while it
    /// waits); any other's, or one whose account didn't read either, may have
    /// been sent (`deliveryUncertain`, which the extension shows as such). Both
    /// are never resent.
    public static func completedDeliveryUnread(nodeBacked: Bool) -> LocalAPIDeliveryState {
        nodeBacked ? .waitingForNode : .deliveryUncertain
    }
}

public struct LocalAPIDeliveryResult: Codable, Equatable, Sendable {
    public let requestID: String
    public let jobID: String
    public let state: LocalAPIDeliveryState

    public init(requestID: String, jobID: String, state: LocalAPIDeliveryState) {
        self.requestID = requestID
        self.jobID = jobID
        self.state = state
    }
}

public protocol BrowserReplyDelivering: Sendable {
    func send(draftID: String, expectedHash: String, idempotencyKey: String) async throws
        -> LocalAPIDeliveryResult
}

public final class ReplySendRoute: LocalAPIRoute, @unchecked Sendable {
    public let method = LocalAPIMethod.replySend

    private let deliveryService: any BrowserReplyDelivering

    public init(deliveryService: any BrowserReplyDelivering) {
        self.deliveryService = deliveryService
    }

    public func handle(requestData: Data, requestID: String) async throws -> Data {
        let request: LocalAPIRequest<LocalAPISendParameters> = try decodeRequest(requestData)
        let result = try await deliveryService.send(
            draftID: request.parameters.draftID,
            expectedHash: request.parameters.expectedHash,
            idempotencyKey: request.parameters.idempotencyKey
        )
        return try encodeSuccess(requestID: requestID, result: result)
    }
}
