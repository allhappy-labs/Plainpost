import Foundation

public enum AgentModelError: Error, Equatable {
    case toolsUnsupported(model: String)
    case contextTooLong
    case invalidResponse
    /// The model stopped on a tool result without a word: it never answered.
    case emptyReply
}

/// One user turn against a model: stream text, let the executor run each tool call, and return
/// the assistant and tool messages added so the conversation can keep its history.
public protocol AgentModel: Sendable {
    var displayName: String { get }
    /// Which provider, model and key this is. A chat whose provider's identity changed (another
    /// provider or model chosen, the key changed) starts a new model conversation.
    var identity: String { get }
    func respond(
        messages: [AgentMessage],
        tools: [AgentToolDescriptor],
        onText: @escaping @Sendable (String) async -> Void,
        executeTool: @escaping @Sendable (AgentToolCall) async -> String
    ) async throws -> [AgentMessage]
}

public extension AgentModel {
    var identity: String { displayName }
}
