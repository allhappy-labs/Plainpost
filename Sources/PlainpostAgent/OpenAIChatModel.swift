import Foundation
import PlainpostAI
import PlainpostCore

/// Ask Mail on OpenAI's Responses API, with function calling. Chat Completions won't do:
/// GPT-6 Astra and GPT-6.1 Sol and Terra call tools only through Responses, and GPT-6 Luna
/// only with reasoning off there (developers.openai.com latest-model guide, Nov 2026).
///
/// Requests are stateless (`store: false`), so OpenAI keeps no mail between requests and each
/// one carries the whole turn. Reasoning models must get their reasoning items back with the
/// tool results ("any reasoning items returned in model responses with tool calls must also
/// be passed back"); stateless replies include them encrypted, so within a turn every output
/// item goes back exactly as it arrived. Between turns `AgentMessage` keeps only text and
/// calls, as for the other vendors.
public struct OpenAIChatModel: AgentModel {
    public let configuration: RemoteAIConfiguration
    private let session: URLSession
    private let maxRounds: Int
    /// Routes every request and keeps its usage.
    private let gateway: any ModelGateway

    public var displayName: String { RemoteAIVendor.openAI.displayName }
    /// The model and the key, so choosing another model or changing the key starts afresh.
    /// The key appears only as an in-memory hash.
    public var identity: String { "openai:\(configuration.modelID):\(configuration.apiKey.hashValue)" }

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
        return try await AgentToolLoop.run(&turn, vendor: .openAI, maxRounds: maxRounds,
                                           onText: onText, executeTool: executeTool)
    }

    struct Turn: AgentWireTurn {
        let configuration: RemoteAIConfiguration
        let session: URLSession
        let gateway: any ModelGateway
        let instructions: String?
        let tools: [[String: Any]]
        /// The request's input items, append-only for the turn.
        private(set) var input: [[String: Any]]

        init(configuration: RemoteAIConfiguration, session: URLSession, gateway: any ModelGateway = ModelGateways.device,
             history: [AgentMessage], tools: [AgentToolDescriptor]) {
            self.configuration = configuration
            self.session = session
            self.gateway = gateway
            instructions = AgentToolLoop.systemPrompt(history)
            // Not strict: strict mode needs every property required and closed schemas.
            self.tools = tools.map { tool in
                ["type": "function", "name": tool.name, "description": tool.description,
                 "parameters": tool.parameters.foundationObject, "strict": false] as [String: Any]
            }
            input = Self.items(for: OpenRouterChatModel.trimmedForRequest(history))
        }

        func body(toolsEnabled: Bool) -> [String: Any] {
            var body: [String: Any] = [
                "model": configuration.modelID,
                "input": input,
                "store": false,
                "stream": true,
            ]
            if let instructions { body["instructions"] = instructions }
            if !tools.isEmpty {
                body["tools"] = tools
                body["tool_choice"] = toolsEnabled ? "auto" : "none"
            }
            return body
        }

        mutating func request(
            toolsEnabled: Bool, closingPrompt: String?,
            onText: @escaping @Sendable (String) async -> Void
        ) async throws -> AgentWireRound {
            if let closingPrompt { input.append(["role": "user", "content": closingPrompt]) }
            let meter = try ModelCallMeter(gateway, call: .askMail, provider: .remote(.openAI), model: configuration.modelID)
            let request = try RemoteAIVendor.openAI.urlRequest(
                route: meter.route, apiKey: configuration.apiKey, body: body(toolsEnabled: toolsEnabled), streaming: true
            )
            var parser = OpenAIResponsesStreamParser()
            var usage = ModelUsageStreamReader(vendor: .openAI)
            do {
                try await AgentToolLoop.streamLines(request, vendor: .openAI, session: session) { line in
                    usage.consume(line: line)
                    if let text = try parser.consume(line: line) { await onText(text) }
                }
            } catch {
                await meter.finish(tokens: usage.usage, error: error)
                throw error
            }
            let reply = parser.finish()
            let refused = reply.text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                && (!reply.refusal.isEmpty || reply.incompleteReason == "content_filter")
            await meter.finish(tokens: usage.usage, outcome: refused ? .refused : .completed)
            if refused { throw RemoteAIError(.openAI, .refused(message: reply.refusal)) }
            let truncated = reply.incompleteReason == "max_output_tokens"
            // Arguments cut off at the token limit would run a half-formed call.
            if truncated, !reply.toolCalls.isEmpty { throw RemoteAIError(.openAI, .truncatedBeforeAnswer) }
            input += reply.items
            return AgentWireRound(text: reply.text, toolCalls: reply.toolCalls, truncated: truncated)
        }

        mutating func appendToolResults(_ results: [(call: AgentToolCall, content: String)]) {
            input += results.map {
                ["type": "function_call_output", "call_id": $0.call.id, "output": $0.content] as [String: Any]
            }
        }

        /// The earlier history as input items: text messages, and each call and its output as
        /// `function_call` / `function_call_output` items. A call without its output (or the
        /// reverse), which a stopped turn can leave, is left out, as the API refuses either.
        static func items(for history: [AgentMessage]) -> [[String: Any]] {
            let calledIDs = Set(history.flatMap { message -> [String] in
                if case let .assistant(_, calls) = message { calls.map(\.id) } else { [] }
            })
            let answeredIDs = Set(history.compactMap { message -> String? in
                if case let .tool(callID, _, _) = message { callID } else { nil }
            })
            return history.flatMap { message -> [[String: Any]] in
                switch message {
                case .system:
                    return []
                case let .user(text):
                    return [["role": "user", "content": text]]
                case let .assistant(text, calls):
                    let said: [[String: Any]] = text.isEmpty ? [] : [["role": "assistant", "content": text]]
                    return said + calls.filter { answeredIDs.contains($0.id) }.map {
                        ["type": "function_call", "call_id": $0.id, "name": $0.name, "arguments": $0.argumentsJSON]
                    }
                case let .tool(callID, _, content):
                    return calledIDs.contains(callID)
                        ? [["type": "function_call_output", "call_id": callID, "output": content]] : []
                }
            }
        }
    }
}

/// Reads one streamed Responses API reply: text as it arrives, and every output item whole
/// (reasoning with its encrypted content, function calls with their arguments) to send back.
struct OpenAIResponsesStreamParser {
    struct Reply {
        var text: String
        var refusal: String
        var toolCalls: [AgentToolCall]
        var items: [[String: Any]]
        var incompleteReason: String?
    }

    private var items: [[String: Any]] = []
    private var finalOutput: [[String: Any]]?
    private var text = ""
    private var refusal = ""
    private var incompleteReason: String?

    /// The text one line carries, if any. Throws the error an event reports.
    mutating func consume(line: String) throws -> String? {
        guard line.hasPrefix("data:") else { return nil }   // "event:" names, blank lines
        let payload = line.dropFirst(5).trimmingCharacters(in: .whitespaces)
        guard payload != "[DONE]",
              let object = (try? JSONSerialization.jsonObject(with: Data(payload.utf8))) as? [String: Any] else { return nil }
        switch object["type"] as? String {
        case "response.output_text.delta":
            let delta = object["delta"] as? String ?? ""
            text += delta
            return delta.isEmpty ? nil : delta
        case "response.refusal.delta":
            refusal += object["delta"] as? String ?? ""
        case "response.output_item.done":
            if let item = object["item"] as? [String: Any] { items.append(item) }
        case "response.completed", "response.incomplete":
            let response = object["response"] as? [String: Any]
            finalOutput = response?["output"] as? [[String: Any]]
            incompleteReason = (response?["incomplete_details"] as? [String: Any])?["reason"] as? String
        case "response.failed", "error":
            throw OpenAIStreamError.from(object)
        default:
            break
        }
        return nil
    }

    func finish() -> Reply {
        // The finished response repeats every item; the per-item events are the fallback.
        let output = (finalOutput?.isEmpty == false ? finalOutput : nil) ?? items
        let toolCalls = output.compactMap { item -> AgentToolCall? in
            guard item["type"] as? String == "function_call", let callID = item["call_id"] as? String,
                  let name = item["name"] as? String else { return nil }
            let arguments = item["arguments"] as? String ?? ""
            return AgentToolCall(id: callID, name: name, argumentsJSON: arguments.isEmpty ? "{}" : arguments)
        }
        return Reply(text: text, refusal: refusal, toolCalls: toolCalls, items: output, incompleteReason: incompleteReason)
    }
}

enum OpenAIStreamError {
    /// The error a `response.failed` event or an `error` event stands for.
    static func from(_ object: [String: Any]) -> RemoteAIError {
        let error = (object["response"] as? [String: Any])?["error"] as? [String: Any]
            ?? object["error"] as? [String: Any]
            ?? object
        return RemoteAIVendor.openAI.requestError(status: 0, object: ["error": error])
    }
}
