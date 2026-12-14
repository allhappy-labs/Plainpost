import Foundation
import PlainpostCore

/// What every request to a vendor shares: its endpoint, headers and error bodies. The AI
/// provider and the Ask Mail models both build their requests here.
public extension RemoteAIVendor {
    /// OpenRouter: OpenAI-style Chat Completions. OpenAI: the Responses API, because GPT-6
    /// Astra and GPT-6.1 Sol/Terra call tools only there ("support Chat Completions, but tool
    /// calling requires Responses", developers.openai.com latest-model guide). Anthropic: the
    /// Messages API.
    var endpoint: URL {
        switch self {
        case .anthropic: URL(string: "https://api.anthropic.com/v1/messages")!
        case .openAI: URL(string: "https://api.openai.com/v1/responses")!
        case .openRouter: URL(string: "https://openrouter.ai/api/v1/chat/completions")!
        }
    }

    /// A POST of `body` (JSON, sorted keys) with the vendor's headers, to where the model
    /// gateway routed the call (`ModelCallMeter`): no request is built without a route. For
    /// Anthropic models that take it, the body also opts into server-side refusal fallbacks
    /// (see `AnthropicWire.acceptsServerFallbacks`).
    func urlRequest(route: ModelRoute, apiKey: String, body: [String: Any], streaming: Bool) throws -> URLRequest {
        guard route.vendor == self, let endpoint = route.endpoint else {
            throw ModelRouteRefusal(reason: .providerUnavailable, providerID: providerID, feature: .generate)
        }
        var body = body
        var request = URLRequest(url: endpoint)
        request.httpMethod = "POST"
        request.timeoutInterval = 120
        request.addValue("application/json", forHTTPHeaderField: "Content-Type")
        if streaming { request.addValue("text/event-stream", forHTTPHeaderField: "Accept") }
        switch self {
        case .anthropic:
            request.addValue(apiKey, forHTTPHeaderField: "x-api-key")
            request.addValue(AnthropicWire.apiVersion, forHTTPHeaderField: "anthropic-version")
            if let model = body["model"] as? String, AnthropicWire.acceptsServerFallbacks(model) {
                body["fallbacks"] = "default"
                request.addValue(AnthropicWire.fallbackBeta, forHTTPHeaderField: "anthropic-beta")
            }
        case .openAI:
            request.addValue("Bearer \(apiKey)", forHTTPHeaderField: "Authorization")
        case .openRouter:
            request.addValue("Bearer \(apiKey)", forHTTPHeaderField: "Authorization")
            request.addValue("Plainpost", forHTTPHeaderField: "X-Title")
        }
        request.httpBody = try JSONSerialization.data(withJSONObject: body, options: [.sortedKeys])
        return request
    }

    /// The failure a non-2xx reply (or a 2xx one that carries an error) stands for.
    func requestError(status: Int, body: Data) -> RemoteAIError {
        let object = (try? JSONSerialization.jsonObject(with: body)) as? [String: Any]
        return requestError(status: status, object: object)
    }

    func requestError(status: Int, object: [String: Any]?) -> RemoteAIError {
        let error = object?["error"] as? [String: Any]
        let message = error?["message"] as? String ?? ""
        switch self {
        case .anthropic:
            // {"type":"error","error":{"type":"overloaded_error","message":"…"}}
            let type = error?["type"] as? String
            let mapped = type.flatMap(AnthropicWire.status(forErrorType:))
            return RemoteAIError(self, .requestFailed(status: (200..<300).contains(status) ? (mapped ?? 502) : status,
                                                      message: message))
        case .openAI:
            // {"error":{"message":"…","type":"…","code":"insufficient_quota"}}
            let code = error?["code"] as? String ?? error?["type"] as? String
            // An exhausted balance is a 429 with this code; it needs the user, not a retry.
            if code == "insufficient_quota" { return RemoteAIError(self, .requestFailed(status: 402, message: message)) }
            let resolved = (200..<300).contains(status) || status == 0
                ? (code.flatMap(OpenAIWire.status(forErrorCode:)) ?? 502) : status
            return RemoteAIError(self, .requestFailed(status: resolved, message: message))
        case .openRouter:
            let code = (error?["code"] as? Int) ?? ((200..<300).contains(status) ? 502 : status)
            return RemoteAIError(self, .requestFailed(status: code, message: message))
        }
    }

    /// The error a transport failure stands for: cancellation stays cancellation.
    func transportError(_ error: Error) -> Error {
        if error is RemoteAIError { return error }
        if error is CancellationError || (error as? URLError)?.code == .cancelled { return CancellationError() }
        return RemoteAIError(self, error is URLError ? .unreachable : .invalidResponse)
    }
}

/// Anthropic Messages API specifics (claude-api skill, Nov 2026).
public enum AnthropicWire {
    /// The `anthropic-version` header value the skill's raw-HTTP examples send. On this
    /// version `temperature`, `top_p` and `top_k` are rejected on every model, so no request
    /// sends them.
    public static let apiVersion = "2026-10-21"
    /// The beta that takes `fallbacks: "default"`.
    public static let fallbackBeta = "server-side-fallback-2026-07-01"
    /// Room for a non-streamed reply, thinking included (thinking counts towards it).
    public static let completionMaxTokens = 16_000
    /// Room for a streamed reply, thinking included.
    public static let streamMaxTokens = 64_000

    /// Models whose safety classifiers can decline a request (HTTP 200, `stop_reason:
    /// "refusal"`) and that take server-side fallbacks: the API then re-runs a declined
    /// request on the model Anthropic recommends for that refusal category. Claude Haiku 5.5
    /// rejects `fallbacks` (it has no server-side fallback); other models aren't sent it.
    public static func acceptsServerFallbacks(_ modelID: String) -> Bool {
        ["claude-opus-5-5", "claude-sonnet-5-5", "claude-opus-5", "claude-fable-5-1", "claude-fable-5-2"]
            .contains(modelID)
    }

    /// The HTTP status an error type stands for, for errors sent inside a stream.
    public static func status(forErrorType type: String) -> Int? {
        switch type {
        case "invalid_request_error": 400
        case "authentication_error": 401
        case "billing_error": 402
        case "permission_error": 403
        case "not_found_error": 404
        case "request_too_large": 413
        case "rate_limit_error": 429
        case "api_error": 500
        case "timeout_error": 504
        case "overloaded_error": 529
        default: nil
        }
    }

    /// `schema` in the subset structured outputs accept: every object closed with
    /// `additionalProperties: false`, and no numeric, string-length or item-count limits
    /// (the prompt still states them, so the model still sees them).
    public static func structuredOutputSchema(_ schema: [String: Any]) -> [String: Any] {
        var result: [String: Any] = [:]
        for (key, value) in schema {
            switch key {
            case "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf",
                 "minLength", "maxLength", "maxItems", "minItems", "uniqueItems":
                continue
            case "properties":
                let properties = value as? [String: Any] ?? [:]
                result[key] = properties.mapValues { ($0 as? [String: Any]).map(structuredOutputSchema) ?? $0 }
            case "items":
                result[key] = (value as? [String: Any]).map(structuredOutputSchema) ?? value
            case "anyOf", "allOf":
                result[key] = (value as? [[String: Any]])?.map(structuredOutputSchema) ?? value
            default:
                result[key] = value
            }
        }
        if result["type"] as? String == "object" { result["additionalProperties"] = false }
        return result
    }
}

enum OpenAIWire {
    /// The HTTP status an error code stands for, for errors sent inside a stream.
    static func status(forErrorCode code: String) -> Int? {
        switch code {
        case "invalid_api_key", "authentication_error": 401
        case "insufficient_quota": 402
        case "model_not_found": 404
        case "rate_limit_exceeded": 429
        case "context_length_exceeded", "invalid_request_error", "invalid_prompt": 400
        case "server_error": 500
        default: nil
        }
    }
}
