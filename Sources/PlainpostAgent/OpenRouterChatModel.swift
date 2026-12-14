import Foundation
import PlainpostAI
import PlainpostCore

/// Remembers, per model, whether OpenRouter says it can call tools.
actor OpenRouterModelCatalog {
    static let shared = OpenRouterModelCatalog()
    private var supportsTools: [String: Bool] = [:]
    private var loaded = false

    func supportsTools(modelID: String, session: URLSession, apiKey: String) async -> Bool? {
        if !loaded {
            loaded = true
            var request = URLRequest(url: URL(string: "https://openrouter.ai/api/v1/models")!)
            request.timeoutInterval = 20
            request.addValue("Bearer \(apiKey)", forHTTPHeaderField: "Authorization")
            if let (data, _) = try? await session.data(for: request),
               let models = ((try? JSONSerialization.jsonObject(with: data)) as? [String: Any])?["data"] as? [[String: Any]] {
                for model in models {
                    guard let id = model["id"] as? String else { continue }
                    supportsTools[id] = (model["supported_parameters"] as? [String])?.contains("tools") ?? false
                }
            }
        }
        return supportsTools[modelID]
    }
}

public struct OpenRouterChatModel: AgentModel {
    public let configuration: RemoteAIConfiguration
    private let session: URLSession
    private let maxRounds: Int
    private let checksToolSupport: Bool
    /// Routes every request and keeps its usage.
    private let gateway: any ModelGateway

    public var displayName: String { RemoteAIVendor.openRouter.displayName }
    /// The model and the key, so choosing another model or changing the key starts afresh.
    /// The key appears only as an in-memory hash.
    public var identity: String { "openrouter:\(configuration.modelID):\(configuration.apiKey.hashValue)" }

    public static let defaultMaxRounds = RemoteAgentModel.defaultMaxRounds

    public init(configuration: RemoteAIConfiguration, session: URLSession = .shared,
                maxRounds: Int = defaultMaxRounds, checksToolSupport: Bool = true,
                gateway: any ModelGateway = ModelGateways.device) {
        self.configuration = configuration; self.session = session
        self.maxRounds = maxRounds; self.checksToolSupport = checksToolSupport
        self.gateway = gateway
    }

    public func respond(
        messages: [AgentMessage], tools: [AgentToolDescriptor],
        onText: @escaping @Sendable (String) async -> Void,
        executeTool: @escaping @Sendable (AgentToolCall) async -> String
    ) async throws -> [AgentMessage] {
        if checksToolSupport, !tools.isEmpty,
           await OpenRouterModelCatalog.shared.supportsTools(modelID: configuration.modelID, session: session, apiKey: configuration.apiKey) == false {
            throw AgentModelError.toolsUnsupported(model: configuration.modelID)
        }
        var turn = Turn(configuration: configuration, session: session, gateway: gateway, history: messages, tools: tools)
        return try await AgentToolLoop.run(&turn, vendor: .openRouter, maxRounds: maxRounds,
                                           onText: onText, executeTool: executeTool)
    }

    static var answerNowPrompt: String { AgentToolLoop.answerNowPrompt }

    /// OpenRouter's Chat Completions keep no reasoning between requests, so each request sends
    /// the history as `AgentMessage`s, trimmed afresh.
    private struct Turn: AgentWireTurn {
        let configuration: RemoteAIConfiguration
        let session: URLSession
        let gateway: any ModelGateway
        var history: [AgentMessage]
        let tools: [AgentToolDescriptor]

        mutating func request(
            toolsEnabled: Bool, closingPrompt: String?,
            onText: @escaping @Sendable (String) async -> Void
        ) async throws -> AgentWireRound {
            let meter = try ModelCallMeter(gateway, call: .askMail, provider: .remote(.openRouter), model: configuration.modelID)
            let request = try RemoteAIVendor.openRouter.urlRequest(
                route: meter.route,
                apiKey: configuration.apiKey,
                // A closing prompt goes after the trim: as the last user message it would
                // otherwise count as the question, and this turn's tool results would be cut
                // as earlier ones.
                body: OpenRouterChatModel.requestBody(
                    model: configuration.modelID,
                    messages: OpenRouterChatModel.trimmedForRequest(history) + (closingPrompt.map { [.user($0)] } ?? []),
                    tools: tools, toolChoice: toolsEnabled ? "auto" : "none"
                ),
                streaming: true
            )
            var parser = OpenRouterStreamParser()
            var usage = ModelUsageStreamReader(vendor: .openRouter)
            do {
                try await AgentToolLoop.streamLines(request, vendor: .openRouter, session: session) { line in
                    usage.consume(line: line)
                    for event in try parser.consume(line: line) {
                        if case let .text(chunk) = event { await onText(chunk) }
                    }
                }
            } catch {
                await meter.finish(tokens: usage.usage, error: error)
                throw error
            }
            await meter.finish(tokens: usage.usage, outcome: .completed)
            let result = parser.finish()
            history.append(.assistant(text: result.text, toolCalls: result.toolCalls))
            return AgentWireRound(text: result.text, toolCalls: result.toolCalls, truncated: result.finishReason == "length")
        }

        mutating func appendToolResults(_ results: [(call: AgentToolCall, content: String)]) {
            history += results.map { .tool(callID: $0.call.id, name: $0.call.name, content: $0.content) }
        }
    }

    /// OpenRouter passes on the provider's "too long" refusal as a 400 (or 413) with its words.
    static func isContextOverflow(_ error: RemoteAIError) -> Bool { error.isContextOverflow }

    // MARK: - What a request sends

    /// Messages before the current question kept per request, at most.
    static let historyMessageLimit = 30
    /// Characters a request's messages may hold, about 15k tokens.
    static let historyCharacterBudget = 60_000
    /// An earlier turn's tool result is cut to this many characters.
    static let earlierToolResultLimit = 500

    /// What one request sends of a long chat: the system prompt, the current question and
    /// everything after it whole, and before it the newest `historyMessageLimit` messages with
    /// tool results shortened. Over `historyCharacterBudget`, the oldest tool rounds go first,
    /// then the oldest messages. A tool call and its results always go or stay together.
    static func trimmedForRequest(_ messages: [AgentMessage]) -> [AgentMessage] {
        let system = messages.filter { if case .system = $0 { true } else { false } }
        let rest = messages.filter { if case .system = $0 { false } else { true } }
        let currentStart = rest.lastIndex { if case .user = $0 { true } else { false } } ?? 0
        var start = min(max(0, currentStart - historyMessageLimit), currentStart)
        while start < currentStart, case .tool = rest[start] { start += 1 }   // never a result without its call
        var earlier = rest[start..<currentStart].map(shortened)
        let current = Array(rest[currentStart...])
        let fixedSize = (system + current).reduce(0) { $0 + characterCount($1) }
        var size: Int { fixedSize + earlier.reduce(0) { $0 + characterCount($1) } }
        while size > historyCharacterBudget, !earlier.isEmpty {
            if let round = earlier.firstIndex(where: { if case let .assistant(_, calls) = $0 { !calls.isEmpty } else { false } }) {
                var end = round + 1
                while end < earlier.count, case .tool = earlier[end] { end += 1 }
                earlier.removeSubrange(round..<end)
            } else {
                earlier.removeFirst()
            }
        }
        return system + earlier + current
    }

    private static func shortened(_ message: AgentMessage) -> AgentMessage {
        guard case let .tool(callID, name, content) = message, content.count > earlierToolResultLimit else { return message }
        return .tool(callID: callID, name: name, content: String(content.prefix(earlierToolResultLimit)) + " …[trimmed]")
    }

    static func characterCount(_ message: AgentMessage) -> Int {
        switch message {
        case let .system(text), let .user(text): text.count
        case let .assistant(text, calls): text.count + calls.reduce(0) { $0 + $1.name.count + $1.argumentsJSON.count }
        case let .tool(_, _, content): content.count
        }
    }

    /// `toolChoice` "none" keeps the tools described (the history refers to them) but asks for text.
    static func requestBody(model: String, messages: [AgentMessage], tools: [AgentToolDescriptor],
                            toolChoice: String = "auto") -> [String: Any] {
        var body: [String: Any] = [
            "model": model,
            "stream": true,
            "messages": messages.map(json(for:)),
        ]
        if !tools.isEmpty {
            body["tool_choice"] = toolChoice
            body["tools"] = tools.map { tool in
                ["type": "function",
                 "function": ["name": tool.name, "description": tool.description,
                              "parameters": tool.parameters.foundationObject]] as [String: Any]
            }
        }
        return body
    }

    private static func json(for message: AgentMessage) -> [String: Any] {
        switch message {
        case let .system(text): ["role": "system", "content": text]
        case let .user(text): ["role": "user", "content": text]
        case let .assistant(text, toolCalls):
            toolCalls.isEmpty
                ? ["role": "assistant", "content": text]
                : ["role": "assistant", "content": text.isEmpty ? NSNull() : text,
                   "tool_calls": toolCalls.map { ["id": $0.id, "type": "function",
                                                  "function": ["name": $0.name, "arguments": $0.argumentsJSON]] }]
        case let .tool(callID, _, content): ["role": "tool", "tool_call_id": callID, "content": content]
        }
    }
}

extension AgentJSON {
    /// The value as Foundation objects, for JSONSerialization.
    var foundationObject: Any {
        switch self {
        case let .string(value): value
        case let .number(value): value.rounded() == value && abs(value) < 1e15 ? Int(value) as Any : value
        case let .bool(value): value
        case .null: NSNull()
        case let .array(values): values.map(\.foundationObject)
        case let .object(values): values.mapValues(\.foundationObject)
        }
    }
}
