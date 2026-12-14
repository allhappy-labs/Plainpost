#if canImport(FoundationModels)
import Foundation
import FoundationModels
import PlainpostAI

/// Apple's on-device model. Its session runs the tool loop itself; each tool hands the call
/// to the shared executor, so the same safety rules apply as for OpenRouter.
public struct FoundationChatModel: AgentModel {
    /// Routes every turn and keeps its call count and duration (the model reports no tokens).
    private let gateway: any ModelGateway

    public init(gateway: any ModelGateway = ModelGateways.device) { self.gateway = gateway }
    public var displayName: String { "On-device model" }
    public var identity: String { "foundation" }

    public func respond(
        messages: [AgentMessage], tools: [AgentToolDescriptor],
        onText: @escaping @Sendable (String) async -> Void,
        executeTool: @escaping @Sendable (AgentToolCall) async -> String
    ) async throws -> [AgentMessage] {
        let instructions = messages.compactMap { if case let .system(text) = $0 { text } else { nil } }.joined(separator: "\n\n")
        let dynamicTools = try tools.map { descriptor in
            FoundationAgentTool(name: descriptor.name, description: descriptor.description,
                                parameters: try Self.generationSchema(for: descriptor), execute: executeTool)
        }
        let prompt = Self.prompt(from: messages)
        let gateway = self.gateway
        do {
            let response = try await FoundationChatGate.shared.run {
                // Timed inside the gate: waiting for another request isn't this call's duration.
                let meter = try ModelCallMeter(gateway, call: .askMail, provider: .foundation, model: Self.modelID)
                do {
                    let session = LanguageModelSession(model: .default, tools: dynamicTools, instructions: instructions)
                    let content = try await session.respond(to: prompt).content
                    await meter.finish(tokens: nil, error: nil)
                    return content
                } catch {
                    await meter.finish(tokens: nil, error: error)
                    throw error
                }
            }
            await onText(response)
            return [.assistant(text: response, toolCalls: [])]
        } catch {
            if Self.isContextOverflow(error) { throw AgentModelError.contextTooLong }
            throw error
        }
    }

    /// The model name usage records carry.
    static let modelID = "apple-foundation-system"

    /// Earlier turns as plain text, then the newest question. The on-device session starts fresh each turn.
    static func prompt(from messages: [AgentMessage]) -> String {
        var lines: [String] = []
        // The data message that follows the system prompt stays, whatever the window drops.
        let context = messages.first { if case let .user(text) = $0 { text.hasPrefix(AgentConversation.contextOpening) } else { false } }
        let window = messages.suffix(12).filter { $0 != context }
        for message in (context.map { [$0] } ?? []) + window {
            switch message {
            case let .user(text): lines.append("User: \(text)")
            case let .assistant(text, _) where !text.isEmpty: lines.append("Assistant: \(text)")
            default: break
            }
        }
        return lines.joined(separator: "\n")
    }

    /// The 26 SDK reports overflow as `GenerationError`; the 27 runtime as `LanguageModelError`.
    static func isContextOverflow(_ error: any Error) -> Bool {
        if case LanguageModelSession.GenerationError.exceededContextWindowSize = error { return true }
        if #available(iOS 27.0, macOS 27.0, *), case LanguageModelError.contextSizeExceeded = error { return true }
        return false
    }

    static func generationSchema(for descriptor: AgentToolDescriptor) throws -> GenerationSchema {
        try GenerationSchema(root: dynamicSchema(name: descriptor.name, json: descriptor.parameters), dependencies: [])
    }

    private static func dynamicSchema(name: String, json: AgentJSON) -> DynamicGenerationSchema {
        let description = json["description"]?.string
        switch json["type"]?.string {
        case "object":
            let required = Set((json["required"]?.array ?? []).compactMap(\.string))
            let properties = (json["properties"]?.object ?? [:]).sorted { $0.key < $1.key }.map { key, value in
                DynamicGenerationSchema.Property(
                    name: key, description: value["description"]?.string,
                    schema: dynamicSchema(name: "\(name)_\(key)", json: value), isOptional: !required.contains(key)
                )
            }
            return DynamicGenerationSchema(name: name, description: description, properties: properties)
        case "array":
            return DynamicGenerationSchema(arrayOf: dynamicSchema(name: "\(name)_item", json: json["items"] ?? ["type": "string"]))
        case "integer": return DynamicGenerationSchema(type: Int.self)
        case "number": return DynamicGenerationSchema(type: Double.self)
        case "boolean": return DynamicGenerationSchema(type: Bool.self)
        default:
            if let choices = json["enum"]?.array?.compactMap(\.string), !choices.isEmpty {
                return DynamicGenerationSchema(name: name, description: description, anyOf: choices)
            }
            return DynamicGenerationSchema(type: String.self)
        }
    }
}

/// Hands every call back to the shared executor; it never runs anything itself.
struct FoundationAgentTool: Tool {
    typealias Arguments = GeneratedContent
    let name: String
    let description: String
    let parameters: GenerationSchema
    let execute: @Sendable (AgentToolCall) async -> String

    @concurrent func call(arguments: GeneratedContent) async throws -> String {
        try Task.checkCancellation()   // stopped: the session's next call runs nothing
        return await execute(AgentToolCall(id: UUID().uuidString, name: name, argumentsJSON: arguments.jsonString))
    }
}

/// The on-device model handles one request at a time.
actor FoundationChatGate {
    static let shared = FoundationChatGate()
    private var busy = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func run<T: Sendable>(_ work: @Sendable () async throws -> T) async throws -> T {
        while busy { await withCheckedContinuation { waiters.append($0) } }
        busy = true
        defer { busy = false; if !waiters.isEmpty { waiters.removeFirst().resume() } }
        return try await work()
    }
}
#endif
