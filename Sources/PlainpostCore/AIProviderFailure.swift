/// Why a remote AI provider refused or failed a request, in words the person can act on.
/// The raw value crosses XPC in `operationFailed`'s detail, after `MailActionRefusal`'s 1–18;
/// the vendor does not, so a screen that knows the chosen vendor passes it to
/// `message(for:)`, and `message` names no vendor.
public enum AIProviderFailure: Int, Sendable, CaseIterable {
    case notConfigured = 101
    case unauthorized = 102
    case paymentRequired = 103
    case unknownModel = 104
    case rateLimited = 105
    case unreachable = 106
    case upstreamFailed = 107
    case emptyReply = 108
    case truncated = 109
    case badRequest = 110
    case flagged = 111
    /// The key works but may not use this model (Anthropic's `permission_error`, OpenAI's
    /// 403 for a model or region the account can't use).
    case noAccess = 112

    /// The reason without naming a vendor.
    public var message: String { message(for: nil) }

    /// The reason naming `vendor`, or the AI provider in general when it is nil.
    public func message(for vendor: RemoteAIVendor?) -> String {
        let name = vendor?.displayName
        let provider = name ?? "The AI provider"
        let onProvider = name.map { " on \($0)" } ?? ""
        switch self {
        case .notConfigured:
            // Every vendor's name starts with a vowel. Only OpenRouter has no preset model.
            guard let vendor else { return "Add an API key and model in Settings." }
            return "Add an \(vendor.displayName) API key\(vendor == .openRouter ? " and model" : "") in Settings."
        case .unauthorized: return "\(provider) rejected the API key. Check it in Settings."
        case .paymentRequired: return name.map { "Your \($0) account is out of credits." } ?? "Your AI provider account is out of credits."
        case .unknownModel: return "\(name ?? "The AI provider") doesn’t know this model. Check the model name in Settings."
        case .rateLimited: return "\(provider) is rate limiting requests. Try again shortly."
        case .unreachable: return "Plainpost couldn’t reach \(name ?? "the AI provider"). Check your connection and try again."
        case .upstreamFailed: return "The model’s provider failed\(onProvider). Try again or choose another model."
        case .emptyReply: return "The model returned an empty reply. Try another model."
        case .truncated: return "The model used its whole reply allowance before answering. Try a model without extended reasoning."
        case .badRequest: return "\(provider) refused the request. This model may not support it; try another model."
        case .noAccess:
            return "\(name.map { "Your \($0)" } ?? "Your") API key can’t use this model. Choose another model or check your account’s access."
        case .flagged: return "\(name.map { "\($0)’s" } ?? "The AI provider’s") safety checks flagged this request. Try rephrasing it."
        }
    }

    /// Retrying the same request can't succeed until the person changes something.
    public var isPermanent: Bool {
        switch self {
        // An empty reply is often a flaky upstream; the next attempt usually answers.
        case .rateLimited, .unreachable, .upstreamFailed, .emptyReply: false
        default: true
        }
    }

    /// Recovers the failure from a job's stored message after it crossed a process boundary.
    /// The message may name any vendor or none.
    public init?(message: String) {
        let vendors: [RemoteAIVendor?] = [nil] + RemoteAIVendor.allCases
        guard let match = Self.allCases.first(where: { failure in
            vendors.contains { failure.message(for: $0) == message }
        }) else { return nil }
        self = match
    }
}
