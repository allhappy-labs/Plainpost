import Foundation
import PlainpostCore

/// The tokens one call used, the same way for every vendor: `inputTokens` is the prompt that
/// was neither read from nor written to the vendor's cache, so the three input fields add up
/// to the whole prompt; `outputTokens` includes thinking. Pinned by
/// `Protocol/model-gateway-v1/fixtures/usage.json`.
public struct ModelTokenUsage: Codable, Sendable, Equatable {
    public var inputTokens: Int
    public var outputTokens: Int
    public var cacheReadTokens: Int
    public var cacheWriteTokens: Int

    public init(inputTokens: Int, outputTokens: Int, cacheReadTokens: Int = 0, cacheWriteTokens: Int = 0) {
        self.inputTokens = inputTokens
        self.outputTokens = outputTokens
        self.cacheReadTokens = cacheReadTokens
        self.cacheWriteTokens = cacheWriteTokens
    }

    /// The usage a whole (non-streamed) reply reports, if any.
    public static func parse(vendor: RemoteAIVendor, data: Data) -> ModelTokenUsage? {
        guard let object = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] else { return nil }
        return parse(vendor: vendor, response: object)
    }

    public static func parse(vendor: RemoteAIVendor, response: [String: Any]) -> ModelTokenUsage? {
        guard let usage = response["usage"] as? [String: Any] else { return nil }
        return switch vendor {
        case .anthropic: anthropic(usage)
        case .openAI: openAI(usage)
        case .openRouter: openRouter(usage)
        }
    }

    /// Messages API: `input_tokens` already leaves the cache out.
    /// `{"input_tokens":…,"output_tokens":…,"cache_read_input_tokens":…,"cache_creation_input_tokens":…}`
    static func anthropic(_ usage: [String: Any]) -> ModelTokenUsage? {
        let input = int(usage["input_tokens"]), output = int(usage["output_tokens"])
        guard input != nil || output != nil else { return nil }
        return ModelTokenUsage(
            inputTokens: input ?? 0, outputTokens: output ?? 0,
            cacheReadTokens: int(usage["cache_read_input_tokens"]) ?? 0,
            cacheWriteTokens: int(usage["cache_creation_input_tokens"]) ?? 0
        )
    }

    /// Responses API: `input_tokens` includes the cached part; OpenAI charges no cache writes.
    /// `{"input_tokens":…,"input_tokens_details":{"cached_tokens":…},"output_tokens":…}`
    static func openAI(_ usage: [String: Any]) -> ModelTokenUsage? {
        let input = int(usage["input_tokens"]), output = int(usage["output_tokens"])
        guard input != nil || output != nil else { return nil }
        let cached = int((usage["input_tokens_details"] as? [String: Any])?["cached_tokens"]) ?? 0
        return ModelTokenUsage(inputTokens: max(0, (input ?? 0) - cached), outputTokens: output ?? 0,
                               cacheReadTokens: cached, cacheWriteTokens: 0)
    }

    /// Chat Completions on OpenRouter: `prompt_tokens` includes both cache parts.
    /// `{"prompt_tokens":…,"completion_tokens":…,"prompt_tokens_details":{"cached_tokens":…,"cache_write_tokens":…}}`
    static func openRouter(_ usage: [String: Any]) -> ModelTokenUsage? {
        let prompt = int(usage["prompt_tokens"]), completion = int(usage["completion_tokens"])
        guard prompt != nil || completion != nil else { return nil }
        let details = usage["prompt_tokens_details"] as? [String: Any]
        let read = int(details?["cached_tokens"]) ?? 0
        let write = int(details?["cache_write_tokens"]) ?? 0
        return ModelTokenUsage(inputTokens: max(0, (prompt ?? 0) - read - write), outputTokens: completion ?? 0,
                               cacheReadTokens: read, cacheWriteTokens: write)
    }

    /// A whole-number JSON value (JSONSerialization gives NSNumber), else nil.
    static func int(_ value: Any?) -> Int? {
        guard let number = value as? NSNumber, CFGetTypeID(number) != CFBooleanGetTypeID() else { return nil }
        let double = number.doubleValue
        guard double.rounded() == double, double >= 0, double < 9.0e15 else { return nil }
        return number.intValue
    }
}

/// Reads the usage out of one streamed reply's server-sent events, beside whatever reads its
/// text. Only events that report usage are decoded:
/// - Anthropic: `message_start`'s `message.usage` (the prompt), then `message_delta`'s
///   `usage` (cumulative; its fields replace the earlier ones).
/// - OpenAI: `response.completed`, `response.incomplete` or `response.failed`'s `response.usage`.
/// - OpenRouter: the chunk with a top-level `usage`, sent last.
public struct ModelUsageStreamReader: Sendable {
    public let vendor: RemoteAIVendor
    public private(set) var usage: ModelTokenUsage?
    /// Anthropic's fields as reported so far, merged across events.
    private var anthropicFields: [String: Int] = [:]

    public init(vendor: RemoteAIVendor) { self.vendor = vendor }

    public mutating func consume(line: String) {
        guard line.hasPrefix("data:"), line.contains("usage") else { return }
        let payload = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
        guard let object = (try? JSONSerialization.jsonObject(with: Data(payload.utf8))) as? [String: Any] else { return }
        switch vendor {
        case .anthropic:
            let fields: [String: Any]? = switch object["type"] as? String {
            case "message_start": (object["message"] as? [String: Any])?["usage"] as? [String: Any]
            case "message_delta": object["usage"] as? [String: Any]
            default: nil
            }
            guard let fields else { return }
            for key in ["input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"] {
                if let value = ModelTokenUsage.int(fields[key]) { anthropicFields[key] = value }
            }
            usage = ModelTokenUsage.anthropic(anthropicFields)
        case .openAI:
            switch object["type"] as? String {
            case "response.completed", "response.incomplete", "response.failed":
                if let response = object["response"] as? [String: Any],
                   let parsed = ModelTokenUsage.parse(vendor: .openAI, response: response) { usage = parsed }
            default:
                return
            }
        case .openRouter:
            if let parsed = ModelTokenUsage.parse(vendor: .openRouter, response: object) { usage = parsed }
        }
    }
}
