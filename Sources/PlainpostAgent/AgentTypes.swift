import Foundation

public struct AgentToolDescriptor: Sendable, Equatable {
    public var name: String
    /// What the tool row says while it runs, e.g. "Searching mail".
    public var title: String
    /// What the row says once it worked, e.g. "Searched mail".
    public var doneTitle: String
    /// What the row says when it failed, e.g. "Couldn't search mail".
    public var failedTitle: String
    /// The row's SF Symbol, e.g. "magnifyingglass".
    public var systemImage: String
    public var description: String
    /// A JSON Schema object for the arguments.
    public var parameters: AgentJSON
    /// Whether a result carries text other people wrote (a sender, a subject, a body): once one comes back, the
    /// chat is tainted and every later change says so to the core's policy (agent-actions design, section 4.3). What a
    /// tool may do without asking is the core's to decide, not the descriptor's.
    public var readsUntrusted: Bool
    /// Whether the chat shows a step row while the tool runs. A quiet tool (suggest_followups)
    /// shows none, and its call doesn't count against the turn's tool limit.
    public var showsStep: Bool

    public init(name: String, title: String, doneTitle: String? = nil, failedTitle: String? = nil,
                systemImage: String = "gearshape", description: String, parameters: AgentJSON, readsUntrusted: Bool = false,
                showsStep: Bool = true) {
        self.name = name; self.title = title
        self.doneTitle = doneTitle ?? title; self.failedTitle = failedTitle ?? "\(title) failed"
        self.systemImage = systemImage; self.description = description
        self.parameters = parameters; self.readsUntrusted = readsUntrusted; self.showsStep = showsStep
    }
}

public struct AgentToolCall: Sendable, Equatable, Codable {
    public var id: String
    public var name: String
    public var argumentsJSON: String
    public init(id: String, name: String, argumentsJSON: String) {
        self.id = id; self.name = name; self.argumentsJSON = argumentsJSON
    }
}

public enum AgentMessage: Sendable, Equatable, Codable {
    case system(String)
    case user(String)
    case assistant(text: String, toolCalls: [AgentToolCall])
    case tool(callID: String, name: String, content: String)
}
