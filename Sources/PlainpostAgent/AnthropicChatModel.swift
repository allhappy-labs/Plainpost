import Foundation
import PlainpostAI
import PlainpostCore

/// Ask Mail on Anthropic's Messages API, with native tool use.
///
/// Thinking and the transcript. Claude Opus 5.5 always thinks, and binds each thinking block's
/// signature to the conversation before it ("preserved thinking": the system prompt, the tool
/// set and every earlier message must come back unchanged, or the block is rejected with a 400
/// on accounts created from 2026-08-31). So within a turn the request only ever grows: the
/// earlier history is converted and trimmed once, when the turn starts, and each reply's
/// content blocks (thinking with its signature included) go back exactly as they arrived,
/// followed by one user message holding all of that round's tool results.
///
/// Between turns `AgentMessage` keeps no thinking blocks, so a new turn replays the earlier
/// ones without them. That is allowed: removing all thinking blocks keeps the transcript
/// valid (only removing some from the middle while keeping later ones breaks it), and each
/// new turn's blocks are produced against, and replayed with, that thinking-free history.
/// The cost is that the model doesn't see its earlier turns' reasoning, only their text and
/// tool calls, as with every other vendor.
public struct AnthropicChatModel: AgentModel {
    public let configuration: RemoteAIConfiguration
    private let session: URLSession
    private let maxRounds: Int
    /// Routes every request and keeps its usage.
    private let gateway: any ModelGateway

    public var displayName: String { RemoteAIVendor.anthropic.displayName }
    /// The model and the key, so choosing another model or changing the key starts afresh.
    /// The key appears only as an in-memory hash.
    public var identity: String { "anthropic:\(configuration.modelID):\(configuration.apiKey.hashValue)" }

    public init(configuration: RemoteAIConfiguration, session: URLSession = .shared,
                maxRounds: Int = RemoteAgentModel.defaultMaxRounds, gateway: any ModelGateway = ModelGateways.device) {
        self.configuration = configuration
        self.session = session
        self.maxRounds = maxRounds
        self.gateway = gateway
    }

    public func respond(
        messages: [AgentMessage], tools: [AgentToolDescriptor],
        onText: @escaping @Sendable (String) async -> Void,
        executeTool: @escaping @Sendable (AgentToolCall) async -> String
    ) async throws -> [AgentMessage] {
        var turn = Turn(configuration: configuration, session: session, gateway: gateway, history: messages, tools: tools)
        return try await AgentToolLoop.run(&turn, vendor: .anthropic, maxRounds: maxRounds,
                                           onText: onText, executeTool: executeTool)
    }

    /// The effort Ask Mail asks for. Claude Opus 5.5 defaults to "medium" and Anthropic advises
    /// setting it explicitly; a model without effort support gets the request without it.
    static let effort = "medium"

    struct Turn: AgentWireTurn {
        let configuration: RemoteAIConfiguration
        let session: URLSession
        let gateway: any ModelGateway
        let system: String?
        let tools: [[String: Any]]
        /// The request's messages, append-only for the turn.
        private(set) var messages: [[String: Any]]
        private var sendsEffort = true

        init(configuration: RemoteAIConfiguration, session: URLSession, gateway: any ModelGateway = ModelGateways.device,
             history: [AgentMessage], tools: [AgentToolDescriptor]) {
            self.configuration = configuration
            self.session = session
            self.gateway = gateway
            system = AgentToolLoop.systemPrompt(history)
            self.tools = tools.map { tool in
                ["name": tool.name, "description": tool.description,
                 "input_schema": tool.parameters.foundationObject] as [String: Any]
            }
            messages = Self.messages(for: OpenRouterChatModel.trimmedForRequest(history))
        }

        func body(toolsEnabled: Bool) -> [String: Any] {
            var body: [String: Any] = [
                "model": configuration.modelID,
                "max_tokens": AnthropicWire.streamMaxTokens,
                "stream": true,
                "messages": messages,
            ]
            // Prompt caching. The transcript only grows, so each request's prefix is the last
            // one's: an explicit breakpoint at the end of the system prompt (tools render
            // before it) keeps the fixed part cached whatever the conversation does, and the
            // top-level automatic breakpoint follows the growing tail. Both use the 5-minute
            // TTL; prefixes below the model's minimum (512 tokens on Opus 5.5) just don't cache.
            if let system {
                body["system"] = [["type": "text", "text": system, "cache_control": ["type": "ephemeral"]]]
            }
            body["cache_control"] = ["type": "ephemeral"]
            if !tools.isEmpty {
                body["tools"] = tools
                // Forced tool use ("any"/"tool") is a 400 on Claude Opus 5.5; "none" keeps
                // the tools declared, so the transcript and its thinking stay valid.
                body["tool_choice"] = ["type": toolsEnabled ? "auto" : "none"]
            }
            if sendsEffort { body["output_config"] = ["effort": AnthropicChatModel.effort] }
            return body
        }

        mutating func request(
            toolsEnabled: Bool, closingPrompt: String?,
            onText: @escaping @Sendable (String) async -> Void
        ) async throws -> AgentWireRound {
            if let closingPrompt { appendUserContent([["type": "text", "text": closingPrompt]]) }
            var parser = AnthropicStreamParser()
            do {
                parser = try await stream(toolsEnabled: toolsEnabled, onText: onText)
            } catch let error as RemoteAIError where sendsEffort && error.rejectsReasoningSetting {
                sendsEffort = false
                parser = try await stream(toolsEnabled: toolsEnabled, onText: onText)
            }
            let reply = parser.finish()
            if reply.stopReason == "refusal" {
                throw RemoteAIError(.anthropic, .refused(message: reply.refusalExplanation ?? ""))
            }
            // A reply cut off at max_tokens may hold a tool call with half its input: never
            // run it.
            if reply.stopReason == "max_tokens", !reply.toolCalls.isEmpty {
                throw RemoteAIError(.anthropic, .truncatedBeforeAnswer)
            }
            if !reply.echo.isEmpty { messages.append(["role": "assistant", "content": reply.echo]) }
            return AgentWireRound(text: reply.text, toolCalls: reply.toolCalls, truncated: reply.stopReason == "max_tokens")
        }

        private func stream(
            toolsEnabled: Bool, onText: @escaping @Sendable (String) async -> Void
        ) async throws -> AnthropicStreamParser {
            let meter = try ModelCallMeter(gateway, call: .askMail, provider: .remote(.anthropic), model: configuration.modelID)
            let request = try RemoteAIVendor.anthropic.urlRequest(
                route: meter.route, apiKey: configuration.apiKey, body: body(toolsEnabled: toolsEnabled), streaming: true
            )
            var parser = AnthropicStreamParser()
            var usage = ModelUsageStreamReader(vendor: .anthropic)
            do {
                try await AgentToolLoop.streamLines(request, vendor: .anthropic, session: session) { line in
                    usage.consume(line: line)
                    if let text = try parser.consume(line: line) { await onText(text) }
                }
            } catch {
                await meter.finish(tokens: usage.usage, error: error)
                throw error
            }
            await meter.finish(tokens: usage.usage, outcome: parser.finalStopReason == "refusal" ? .refused : .completed)
            return parser
        }

        mutating func appendToolResults(_ results: [(call: AgentToolCall, content: String)]) {
            // Every result of a round in one user message: splitting them teaches the model
            // to stop calling tools in parallel.
            appendUserContent(results.map {
                ["type": "tool_result", "tool_use_id": $0.call.id, "content": $0.content] as [String: Any]
            })
        }

        private mutating func appendUserContent(_ blocks: [[String: Any]]) {
            if var last = messages.last, last["role"] as? String == "user",
               let content = last["content"] as? [[String: Any]] {
                last["content"] = content + blocks
                messages[messages.count - 1] = last
            } else {
                messages.append(["role": "user", "content": blocks])
            }
        }

        /// The earlier history as Messages API messages: the system prompt goes apart, tool
        /// results join the user message after their call, and consecutive messages of one
        /// role are merged. A tool call without its result (or a result without its call),
        /// which a stopped turn can leave, is left out, as the API refuses either.
        static func messages(for history: [AgentMessage]) -> [[String: Any]] {
            var messages: [(role: String, content: [[String: Any]])] = []
            func append(_ role: String, _ blocks: [[String: Any]]) {
                guard !blocks.isEmpty else { return }
                if messages.last?.role == role { messages[messages.count - 1].content += blocks } else { messages.append((role, blocks)) }
            }
            for message in history {
                switch message {
                case .system:
                    continue
                case let .user(text):
                    append("user", [["type": "text", "text": text]])
                case let .assistant(text, calls):
                    var blocks: [[String: Any]] = text.isEmpty ? [] : [["type": "text", "text": text]]
                    blocks += calls.map {
                        ["type": "tool_use", "id": $0.id, "name": $0.name,
                         "input": AgentToolLoop.argumentsObject($0.argumentsJSON)]
                    }
                    append("assistant", blocks)
                case let .tool(callID, _, content):
                    append("user", [["type": "tool_result", "tool_use_id": callID, "content": content]])
                }
            }
            // Pair calls with results, both ways.
            for index in messages.indices where messages[index].role == "assistant" {
                let next = index + 1 < messages.count ? messages[index + 1] : nil
                let answered = Set((next?.content ?? []).compactMap { $0["type"] as? String == "tool_result" ? $0["tool_use_id"] as? String : nil })
                messages[index].content.removeAll { $0["type"] as? String == "tool_use" && !answered.contains($0["id"] as? String ?? "") }
            }
            for index in messages.indices where messages[index].role == "user" {
                let previous = index > 0 ? messages[index - 1] : nil
                let called = Set((previous?.content ?? []).compactMap { $0["type"] as? String == "tool_use" ? $0["id"] as? String : nil })
                messages[index].content.removeAll { $0["type"] as? String == "tool_result" && !called.contains($0["tool_use_id"] as? String ?? "") }
            }
            // Emptied messages go, then neighbours of one role merge again; the transcript
            // starts with the user.
            var result: [(role: String, content: [[String: Any]])] = []
            for message in messages where !message.content.isEmpty {
                if result.last?.role == message.role { result[result.count - 1].content += message.content } else { result.append(message) }
            }
            while result.first?.role == "assistant" { result.removeFirst() }
            return result.map { ["role": $0.role, "content": $0.content] }
        }
    }
}

/// Reads one streamed Messages API reply: text as it arrives, and every content block whole
/// (thinking with its signature, tool calls with their input assembled from
/// `input_json_delta` fragments), to send back unchanged.
struct AnthropicStreamParser {
    struct Reply {
        var text: String
        var toolCalls: [AgentToolCall]
        /// The assistant content to send back on the next request of the turn.
        var echo: [[String: Any]]
        var stopReason: String?
        var refusalExplanation: String?
    }

    private var blocks: [Int: [String: Any]] = [:]
    private var partialInputs: [Int: String] = [:]
    private var stopReason: String?
    private var stopDetails: [String: Any]?
    private var text = ""

    /// The reply's stop reason, once `message_delta` has said it.
    var finalStopReason: String? { stopReason }

    /// The text one line carries, if any. Throws the error an event reports.
    mutating func consume(line: String) throws -> String? {
        guard line.hasPrefix("data:") else { return nil }   // "event:" names, blank lines
        let payload = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
        guard let object = (try? JSONSerialization.jsonObject(with: Data(payload.utf8))) as? [String: Any] else { return nil }
        let index = object["index"] as? Int ?? 0
        switch object["type"] as? String {
        case "error":
            // An error after the 200, e.g. overloaded_error mid-stream.
            throw RemoteAIVendor.anthropic.requestError(status: 200, object: object)
        case "content_block_start":
            blocks[index] = object["content_block"] as? [String: Any] ?? [:]
            return nil
        case "content_block_delta":
            let delta = object["delta"] as? [String: Any] ?? [:]
            var block = blocks[index] ?? [:]
            defer { blocks[index] = block }
            switch delta["type"] as? String {
            case "text_delta":
                let piece = delta["text"] as? String ?? ""
                block["text"] = (block["text"] as? String ?? "") + piece
                text += piece
                return piece.isEmpty ? nil : piece
            case "thinking_delta":
                block["thinking"] = (block["thinking"] as? String ?? "") + (delta["thinking"] as? String ?? "")
            case "signature_delta":
                block["signature"] = (block["signature"] as? String ?? "") + (delta["signature"] as? String ?? "")
            case "input_json_delta":
                partialInputs[index, default: ""] += delta["partial_json"] as? String ?? ""
            default:
                break
            }
            return nil
        case "content_block_stop":
            if blocks[index]?["type"] as? String == "tool_use", let json = partialInputs[index] {
                blocks[index]?["input"] = AgentToolLoop.argumentsObject(json.isEmpty ? "{}" : json)
            }
            return nil
        case "message_delta":
            let delta = object["delta"] as? [String: Any]
            if let reason = delta?["stop_reason"] as? String { stopReason = reason }
            if let details = delta?["stop_details"] as? [String: Any] { stopDetails = details }
            return nil
        default:
            return nil   // message_start, ping, message_stop
        }
    }

    func finish() -> Reply {
        // An empty text block can't be sent back (the API refuses empty text).
        var content = blocks.keys.sorted().compactMap { blocks[$0] }
            .filter { !($0["type"] as? String == "text" && ($0["text"] as? String ?? "").isEmpty) }
        // A server-side refusal fallback marks where another model took over with a
        // `fallback` block. Before the last one, only text (and the block itself) may go
        // back: the declined model's thinking and tool calls are dropped, and its tool calls
        // never run.
        if let boundary = content.lastIndex(where: { $0["type"] as? String == "fallback" }) {
            content = content.enumerated().compactMap { offset, block in
                guard offset < boundary else { return block }
                let type = block["type"] as? String
                return type == "text" || type == "fallback" ? block : nil
            }
        }
        let toolCalls = content.compactMap { block -> AgentToolCall? in
            guard block["type"] as? String == "tool_use", let id = block["id"] as? String,
                  let name = block["name"] as? String else { return nil }
            let input = block["input"] as? [String: Any] ?? [:]
            let data = (try? JSONSerialization.data(withJSONObject: input, options: [.sortedKeys])) ?? Data("{}".utf8)
            return AgentToolCall(id: id, name: name, argumentsJSON: String(decoding: data, as: UTF8.self))
        }
        return Reply(text: text, toolCalls: toolCalls, echo: content, stopReason: stopReason,
                     refusalExplanation: stopDetails?["explanation"] as? String)
    }
}
