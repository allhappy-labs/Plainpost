import Foundation
import PlainpostCore

/// One vendor's request bodies and replies for a single-prompt call. Ask Mail's tool loop
/// has its own (PlainpostAgent).
struct RemoteAIDialect {
    let vendor: RemoteAIVendor

    func body(for call: RemoteAICall, modelID: String, streaming: Bool) -> [String: Any] {
        switch vendor {
        case .openRouter: openRouterBody(call, modelID: modelID, streaming: streaming)
        case .openAI: openAIBody(call, modelID: modelID, streaming: streaming)
        case .anthropic: anthropicBody(call, modelID: modelID, streaming: streaming)
        }
    }

    /// Chat Completions. JSON replies ask for temperature 0; streamed translation turns
    /// reasoning down through OpenRouter's `reasoning` object.
    /// No usage parameter: OpenRouter reports usage on every reply, and its `usage: {include: true}` and
    /// `stream_options: {include_usage: true}` are deprecated and do nothing
    /// (https://openrouter.ai/docs/use-cases/usage-accounting). `ModelTokenUsage` reads it.
    private func openRouterBody(_ call: RemoteAICall, modelID: String, streaming: Bool) -> [String: Any] {
        var body: [String: Any] = [
            "model": modelID,
            "messages": [["role": "user", "content": call.prompt]],
            "stream": streaming,
        ]
        switch call.format {
        case let .jsonSchema(name, schema):
            body["temperature"] = 0
            body["response_format"] = [
                "type": "json_schema",
                "json_schema": ["name": name, "strict": false, "schema": schema.value],
            ]
        case .jsonObject:
            body["temperature"] = 0
            body["response_format"] = ["type": "json_object"]
        case .text:
            if streaming { body["temperature"] = 0 }
        }
        if let maxTokens = call.maxTokens { body["max_tokens"] = maxTokens }
        if let effort = call.effort { body["reasoning"] = ["effort": effort] }
        return body
    }

    /// The Responses API, stateless (`store: false`: mail isn't kept on OpenAI's side for
    /// later turns). No `temperature`: reasoning models reject it unless effort is "none".
    private func openAIBody(_ call: RemoteAICall, modelID: String, streaming: Bool) -> [String: Any] {
        var body: [String: Any] = [
            "model": modelID,
            "input": [["role": "user", "content": call.prompt]],
            "store": false,
            "stream": streaming,
        ]
        switch call.format {
        case let .jsonSchema(name, schema):
            body["text"] = ["format": ["type": "json_schema", "name": name, "strict": false, "schema": schema.value]]
        case .jsonObject:
            body["text"] = ["format": ["type": "json_object"]]
        case .text:
            break
        }
        if let maxTokens = call.maxTokens { body["max_output_tokens"] = maxTokens }
        if let effort = call.effort { body["reasoning"] = ["effort": effort] }
        return body
    }

    /// The Messages API. `max_tokens` is required and counts thinking too. No `thinking`
    /// object (adaptive is the default and the only mode Claude Opus 5.5 accepts), no
    /// sampling parameters, no assistant prefill. JSON mode has no equivalent: the prompt asks
    /// for JSON and the reply is searched for it. No prompt caching: each call is one user
    /// message whose shared part (the Smart Inbox instructions, about 200 tokens) is under the
    /// 512-token minimum, and the rest differs every time, so a breakpoint would only add the
    /// cache-write surcharge.
    private func anthropicBody(_ call: RemoteAICall, modelID: String, streaming: Bool) -> [String: Any] {
        var body: [String: Any] = [
            "model": modelID,
            "max_tokens": call.maxTokens ?? (streaming ? AnthropicWire.streamMaxTokens : AnthropicWire.completionMaxTokens),
            "messages": [["role": "user", "content": call.prompt]],
            "stream": streaming,
        ]
        var outputConfig: [String: Any] = [:]
        if let effort = call.effort { outputConfig["effort"] = effort }
        if case let .jsonSchema(_, schema) = call.format {
            outputConfig["format"] = ["type": "json_schema", "schema": AnthropicWire.structuredOutputSchema(schema.value)]
        }
        if !outputConfig.isEmpty { body["output_config"] = outputConfig }
        return body
    }

    // MARK: - Replies

    /// The answer text of a non-streamed reply.
    func replyText(status: Int, data: Data) throws -> String {
        let payload = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any]
        switch vendor {
        case .openRouter: return try openRouterText(status: status, payload: payload)
        case .openAI: return try openAIText(status: status, payload: payload)
        case .anthropic: return try anthropicText(status: status, payload: payload)
        }
    }

    private func openRouterText(status: Int, payload: [String: Any]?) throws -> String {
        // OpenRouter can report a failure inside a 200 response.
        if payload?["error"] is [String: Any] || !(200..<300).contains(status) {
            throw vendor.requestError(status: status, object: payload)
        }
        let choice = (payload?["choices"] as? [[String: Any]])?.first
        let content = Self.openRouterText(of: (choice?["message"] as? [String: Any])?["content"])
        guard !content.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw RemoteAIError(vendor, choice?["finish_reason"] as? String == "length" ? .truncatedBeforeAnswer : .emptyResponse)
        }
        return content
    }

    /// Message content is normally a string, but some upstream providers return a list of
    /// typed parts; only the text parts make up the answer.
    private static func openRouterText(of content: Any?) -> String {
        if let string = content as? String { return string }
        let parts = content as? [[String: Any]] ?? []
        return parts.compactMap { $0["type"] as? String == "text" ? $0["text"] as? String : nil }.joined()
    }

    private func openAIText(status: Int, payload: [String: Any]?) throws -> String {
        guard (200..<300).contains(status) else { throw vendor.requestError(status: status, object: payload) }
        guard let payload else { throw RemoteAIError(vendor, .invalidResponse) }
        if payload["error"] is [String: Any] { throw vendor.requestError(status: status, object: payload) }
        let reply = OpenAIReply(response: payload)
        return try reply.answer(vendor: vendor)
    }

    private func anthropicText(status: Int, payload: [String: Any]?) throws -> String {
        if payload?["type"] as? String == "error" || !(200..<300).contains(status) {
            throw vendor.requestError(status: status, object: payload)
        }
        guard let payload else { throw RemoteAIError(vendor, .invalidResponse) }
        let stopReason = payload["stop_reason"] as? String
        // A declined request is a 200 whose content is empty or a partial to discard.
        if stopReason == "refusal" { throw AnthropicReply.refusal(payload, vendor: vendor) }
        let blocks = payload["content"] as? [[String: Any]] ?? []
        let text = blocks.compactMap { $0["type"] as? String == "text" ? $0["text"] as? String : nil }.joined()
        guard !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw RemoteAIError(vendor, stopReason == "max_tokens" ? .truncatedBeforeAnswer : .emptyResponse)
        }
        return text
    }

    func makeTextEvents() -> RemoteAITextEvents { RemoteAITextEvents(vendor: vendor) }
}

/// What an OpenAI Responses reply says: its text, a refusal, or why it stopped early.
struct OpenAIReply {
    var text = ""
    var refusal = ""
    var incompleteReason: String?

    init() {}

    /// Reads a whole response object (non-streamed, or `response.completed`'s).
    init(response: [String: Any]) {
        for item in response["output"] as? [[String: Any]] ?? [] where item["type"] as? String == "message" {
            for part in item["content"] as? [[String: Any]] ?? [] {
                switch part["type"] as? String {
                case "output_text": text += part["text"] as? String ?? ""
                case "refusal": refusal += part["refusal"] as? String ?? ""
                default: break
                }
            }
        }
        incompleteReason = (response["incomplete_details"] as? [String: Any])?["reason"] as? String
    }

    func answer(vendor: RemoteAIVendor) throws -> String {
        guard text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return text }
        if !refusal.isEmpty { throw RemoteAIError(vendor, .refused(message: refusal)) }
        if incompleteReason == "content_filter" { throw RemoteAIError(vendor, .refused(message: "")) }
        throw RemoteAIError(vendor, incompleteReason == "max_output_tokens" ? .truncatedBeforeAnswer : .emptyResponse)
    }

    /// The error a `response.failed` event or an `error` event stands for.
    static func streamError(_ object: [String: Any], vendor: RemoteAIVendor) -> RemoteAIError {
        let error = (object["response"] as? [String: Any])?["error"] as? [String: Any]
            ?? object["error"] as? [String: Any]
            ?? object
        let code = error["code"] as? String
        let status = code.flatMap(OpenAIWire.status(forErrorCode:)) ?? 502
        return RemoteAIError(vendor, .requestFailed(status: status, message: error["message"] as? String ?? ""))
    }
}

enum AnthropicReply {
    static func refusal(_ message: [String: Any], vendor: RemoteAIVendor) -> RemoteAIError {
        let details = message["stop_details"] as? [String: Any]
        return RemoteAIError(vendor, .refused(message: details?["explanation"] as? String ?? ""))
    }
}

/// Reads the text out of one streamed reply's server-sent events, for any vendor.
struct RemoteAITextEvents {
    let vendor: RemoteAIVendor
    private var sawText = false
    /// OpenRouter's finish_reason or Anthropic's stop_reason.
    private var stopReason: String?
    private var stopDetails: [String: Any]?
    private var openAI = OpenAIReply()
    /// Lines that are not events: a body that turns out to be plain JSON, not a stream.
    private var otherLines = ""

    init(vendor: RemoteAIVendor) { self.vendor = vendor }

    /// Whether `line` is part of an event (not a comment or a blank separator).
    static func isEvent(_ line: String) -> Bool {
        line.hasPrefix("data:") || line.hasPrefix("event:")
    }

    /// The text one line carries, if any. Throws the error an event reports.
    mutating func consume(line: String) throws -> String? {
        guard line.hasPrefix("data:") else {
            // Blank lines, "event:" names (each data object repeats its type) and ": comments"
            // separate events and keep the connection alive.
            if !line.hasPrefix(":"), !line.hasPrefix("event:"), otherLines.utf8.count < 65_536 { otherLines += line }
            return nil
        }
        let payload = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
        guard payload != "[DONE]",
              let object = (try? JSONSerialization.jsonObject(with: Data(payload.utf8))) as? [String: Any]
        else { return nil }
        let text: String? = switch vendor {
        case .openRouter: try openRouterText(object)
        case .anthropic: try anthropicText(object)
        case .openAI: try openAIText(object)
        }
        guard let text, !text.isEmpty else { return nil }
        if !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { sawText = true }
        return text
    }

    private mutating func openRouterText(_ object: [String: Any]) throws -> String? {
        // OpenRouter can report a failure inside a 200 response.
        if object["error"] is [String: Any] { throw vendor.requestError(status: 200, object: object) }
        guard let choice = (object["choices"] as? [[String: Any]])?.first else { return nil }
        if let reason = choice["finish_reason"] as? String { stopReason = reason }
        return (choice["delta"] as? [String: Any])?["content"] as? String
    }

    private mutating func anthropicText(_ object: [String: Any]) throws -> String? {
        switch object["type"] as? String {
        case "error":
            // An error after the 200, e.g. overloaded_error mid-stream.
            throw vendor.requestError(status: 200, object: object)
        case "content_block_delta":
            let delta = object["delta"] as? [String: Any]
            return delta?["type"] as? String == "text_delta" ? delta?["text"] as? String : nil
        case "message_delta":
            let delta = object["delta"] as? [String: Any]
            if let reason = delta?["stop_reason"] as? String { stopReason = reason }
            if let details = delta?["stop_details"] as? [String: Any] { stopDetails = details }
            // Declined: stop here, so nothing after the refusal is read as translation.
            if stopReason == "refusal" {
                throw AnthropicReply.refusal(["stop_details": stopDetails as Any], vendor: vendor)
            }
            return nil
        default:
            return nil
        }
    }

    private mutating func openAIText(_ object: [String: Any]) throws -> String? {
        switch object["type"] as? String {
        case "response.output_text.delta":
            let delta = object["delta"] as? String
            openAI.text += delta ?? ""
            return delta
        case "response.refusal.delta":
            // Declined: stop here, so nothing after the refusal is read as an answer.
            throw RemoteAIError(vendor, .refused(message: object["delta"] as? String ?? ""))
        case "response.incomplete":
            openAI.incompleteReason = ((object["response"] as? [String: Any])?["incomplete_details"]
                as? [String: Any])?["reason"] as? String
            if openAI.incompleteReason == "content_filter" { throw RemoteAIError(vendor, .refused(message: "")) }
            return nil
        case "response.failed", "error":
            throw OpenAIReply.streamError(object, vendor: vendor)
        default:
            return nil
        }
    }

    /// Ends the stream: a reply without any text is a failure, as it is when not streaming.
    func finish() throws {
        guard !sawText else { return }
        if let object = (try? JSONSerialization.jsonObject(with: Data(otherLines.utf8))) as? [String: Any],
           object["error"] is [String: Any] {
            throw vendor.requestError(status: 200, object: object)
        }
        switch vendor {
        case .openAI:
            _ = try openAI.answer(vendor: vendor)
        case .openRouter:
            throw RemoteAIError(vendor, stopReason == "length" ? .truncatedBeforeAnswer : .emptyResponse)
        case .anthropic:
            throw RemoteAIError(vendor, stopReason == "max_tokens" ? .truncatedBeforeAnswer : .emptyResponse)
        }
    }
}
