import Foundation
import PlainpostCore

/// A remote vendor's failure. `errorDescription` is Settings' wording, with the vendor's own
/// message; `failure` is the reason every AI screen shows.
public struct RemoteAIError: Error, Equatable, Sendable {
    public enum Reason: Equatable, Sendable {
        case notConfigured
        /// `status` is the HTTP status, or the one an error sent inside a stream stands for.
        case requestFailed(status: Int, message: String)
        case emptyResponse
        /// The model stopped at its token limit before writing any answer, usually because a
        /// reasoning model spent the whole allowance thinking.
        case truncatedBeforeAnswer
        /// The vendor's safety checks declined the request (Anthropic's `refusal` stop reason,
        /// an OpenAI refusal).
        case refused(message: String)
        /// The request never got an answer: offline, DNS, TLS or a timeout.
        case unreachable
        /// Something other than the network or the vendor failed while reading the reply.
        case invalidResponse
        /// The vendor took the request but its answer stalled past the call's deadline.
        case timedOut
    }

    public let vendor: RemoteAIVendor
    public let reason: Reason

    public init(_ vendor: RemoteAIVendor, _ reason: Reason) {
        self.vendor = vendor
        self.reason = reason
    }

    /// The reason in the words every AI screen shows, naming the vendor.
    public var failureMessage: String { failure.message(for: vendor) }
}

extension RemoteAIError: LocalizedError {
    public var errorDescription: String? {
        let name = vendor.displayName
        switch reason {
        case .notConfigured:
            return "Add an \(name) API key\(vendor.defaultModelID == nil ? " and model" : "")."
        case let .requestFailed(status, message):
            return switch status {
            case 401: "\(name) rejected the API key. \(message)"
            case 402: "Your \(name) account is out of credits. \(message)"
            case 403 where vendor != .openRouter: "\(name) won’t let this API key use this model. \(message)"
            case 404: "\(name) doesn’t know this model. Check the model name. \(message)"
            case 429: "\(name) is rate limiting requests. Try again shortly. \(message)"
            case 529: "\(name) is overloaded. Try again shortly. \(message)"
            default: "\(name) request failed (\(status)). \(message)"
            }
        case .emptyResponse:
            return "\(name) returned an empty reply. Try another model."
        case .truncatedBeforeAnswer:
            return "The model used its whole reply allowance before answering. Try a model without extended reasoning."
        case let .refused(message):
            return "\(name) declined this request. \(message)"
        case .unreachable:
            return AIProviderFailure.unreachable.message(for: vendor)
        case .invalidResponse:
            return "\(name) sent a reply Plainpost couldn’t read. Try again."
        case .timedOut:
            return "\(name) didn’t answer in time. Try again or choose another model."
        }
    }
}

public extension RemoteAIError {
    /// The reason in the words every AI screen shows; Settings keeps `errorDescription`,
    /// which includes the vendor's own message.
    var failure: AIProviderFailure {
        switch reason {
        case .notConfigured: .notConfigured
        case .emptyResponse: .emptyReply
        case .truncatedBeforeAnswer: .truncated
        case .refused: .flagged
        case .unreachable: .unreachable
        case .invalidResponse, .timedOut: .upstreamFailed
        case let .requestFailed(status, _):
            switch status {
            case 401: .unauthorized
            case 402: .paymentRequired
            case 404: .unknownModel
            case 429: .rateLimited
            // OpenRouter answers 403 when its moderation flags the input; Anthropic and OpenAI
            // answer 403 when the key may not use the model (or region).
            case 403: vendor == .openRouter ? .flagged : .noAccess
            case 400, 413, 422: .badRequest
            // 5xx and Anthropic's 529 "overloaded": a later try may work.
            default: .upstreamFailed
            }
        }
    }

    /// Whether the model refused the request for its reasoning or effort setting: a 400 whose
    /// message talks about either. Any other 400 (a bad schema, a too-long prompt) fails as is,
    /// rather than being sent again without the setting.
    var rejectsReasoningSetting: Bool {
        guard case let .requestFailed(status, message) = reason, status == 400 else { return false }
        return message.localizedCaseInsensitiveContains("reasoning")
            || message.localizedCaseInsensitiveContains("effort")
    }

    /// The vendor's "the conversation is too long for this model" refusal.
    var isContextOverflow: Bool {
        guard case let .requestFailed(status, message) = reason, status == 400 || status == 413 else { return false }
        let text = message.lowercased()
        return ["context length", "context_length", "maximum context", "context window", "too many tokens",
                "prompt is too long", "input is too long"]
            .contains { text.contains($0) }
    }
}
