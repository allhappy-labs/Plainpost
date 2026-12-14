import Foundation
import ParleyCore

/// What the user has on screen as the chat runs: one conversation, or a list of mail.
public struct AgentScope: Sendable, Equatable, Codable {
    public enum Kind: String, Sendable, Codable { case conversation, list }

    /// One message of a list as the user sees it.
    public struct Row: Sendable, Equatable, Codable {
        public var id: String
        public var sender: String
        public var subject: String
        public var date: String
        public var isUnread: Bool
        public init(id: String, sender: String, subject: String, date: String, isUnread: Bool) {
            self.id = id; self.sender = sender; self.subject = subject; self.date = date; self.isUnread = isUnread
        }
    }

    public var key: String
    public var title: String
    public var messageIDs: Set<String>
    public var kind: Kind
    /// A list's messages, top first, as far as the chat is told them; empty for a conversation.
    public var rows: [Row]
    /// How many messages the list shows in all, which can be more than `rows`.
    public var totalCount: Int

    public init(key: String, title: String, messageIDs: Set<String>) {
        self.key = key; self.title = title; self.messageIDs = messageIDs
        kind = .conversation; rows = []; totalCount = messageIDs.count
    }

    /// A list on screen: its title and its first `rows`, of `totalCount` messages.
    public static func list(key: String, title: String, rows: [Row], totalCount: Int) -> AgentScope {
        var scope = AgentScope(key: key, title: title, messageIDs: Set(rows.map(\.id)))
        scope.kind = .list
        scope.rows = rows
        scope.totalCount = max(totalCount, rows.count)
        return scope
    }
}

public struct AgentToolError: Error, Equatable {
    public var code: String
    public var message: String
    /// How the model can recover, e.g. which IDs it may use. The executor fills one in for
    /// every error that reaches the model when the tool didn't give its own.
    public var hint: String?
    public init(code: String, message: String, hint: String? = nil) { self.code = code; self.message = message; self.hint = hint }

    public static func unknownID(_ ids: [String]) -> AgentToolError {
        .init(code: "unknown_id", message: "These IDs did not come from an earlier tool result: \(ids.joined(separator: ", "))")
    }
    public static func outOfScope(_ ids: [String]) -> AgentToolError {
        .init(code: "out_of_scope", message: "Only messages in the open conversation can be changed here: \(ids.joined(separator: ", "))")
    }
    public static func invalidArguments(_ message: String) -> AgentToolError { .init(code: "invalid_arguments", message: message) }
    public static func failed(_ message: String) -> AgentToolError { .init(code: "failed", message: message) }

    public var json: AgentJSON {
        var fields: [String: AgentJSON] = ["error": .string(code), "message": .string(message)]
        if let hint { fields["hint"] = .string(hint) }
        return .object(fields)
    }
}

public struct AgentToolContext: Sendable {
    public var knownIDs: Set<String>
    public var scope: AgentScope?
    /// The agent run this call belongs to: the turn's, as its model requests record it.
    public var runID: String
    /// The chat has read text other people wrote (a result of a tool that `readsUntrusted`, or one whose output said
    /// so): the core's policy asks more often once it is (agent-actions design, section 4.3).
    public var tainted: Bool
    public init(knownIDs: Set<String>, scope: AgentScope?, runID: String = "", tainted: Bool = false) {
        self.knownIDs = knownIDs; self.scope = scope; self.runID = runID; self.tainted = tainted
    }

    public func requireKnown(_ ids: [String]) throws {
        let unknown = ids.filter { !knownIDs.contains($0) }
        if !unknown.isEmpty { throw AgentToolError.unknownID(unknown) }
    }

    /// A conversation chat changes only that conversation's messages. A list on screen is
    /// context, not a limit: the chat may act on any message it knows.
    public func requireInScope(_ ids: [String]) throws {
        guard let scope, scope.kind == .conversation else { return }
        let outside = ids.filter { !scope.messageIDs.contains($0) }
        if !outside.isEmpty { throw AgentToolError.outOfScope(outside) }
    }
}

/// What the chat offers to undo: an entry of the app's one undo stack (agent-actions design, O2 A), by its ID. It is
/// data, not a closure: the agent never holds a way to undo anything itself. The chat's host takes the entry back as
/// the person who pressed Undo, as ⌘Z or the toast would.
public struct AgentUndo: Sendable, Equatable {
    public var label: String
    /// The undo stack's entry.
    public var entryID: String
    /// When the entry stops being undoable.
    public var expiresAt: Date
    public init(label: String, entryID: String, expiresAt: Date) {
        self.label = label; self.entryID = entryID; self.expiresAt = expiresAt
    }
}

public struct AgentToolOutput: Sendable {
    public var content: AgentJSON
    public var summary: String
    public var detail: String
    public var blocks: [ParleyBlock]
    public var introducedIDs: [String]
    public var undo: AgentUndo?
    /// What the step's details show when the user expands its row, e.g. the messages it read.
    /// Only the user sees it; the model never does.
    public var detailBlock: ParleyBlock?
    /// The result carries text other people wrote (the action contract's `untrusted`): it taints the chat.
    public var untrusted: Bool
    public init(content: AgentJSON, summary: String, detail: String = "", blocks: [ParleyBlock] = [],
                introducedIDs: [String] = [], undo: AgentUndo? = nil, detailBlock: ParleyBlock? = nil, untrusted: Bool = false) {
        self.content = content; self.summary = summary; self.detail = detail
        self.blocks = blocks; self.introducedIDs = introducedIDs; self.undo = undo; self.detailBlock = detailBlock
        self.untrusted = untrusted
    }
}

/// The user's answer to a confirmation card.
public enum AgentConfirmationAnswer: Sendable, Equatable, ExpressibleByBooleanLiteral {
    case declined
    /// The user wrote in the chat instead of answering the card: nothing runs, and their
    /// message, asked next, says what to do instead.
    case replied
    /// `selection`: the messages the user left ticked on a review card; nil approves the card
    /// as proposed.
    case approved(selection: [String]?)

    public init(approved: Bool) { self = approved ? .approved(selection: nil) : .declined }
    public init(booleanLiteral value: Bool) { self.init(approved: value) }
}

/// What an approved card lets run.
public enum AgentApproval: Sendable, Equatable {
    case asProposed
    /// The ticked messages of a review card, in the card's order, of the ones it proposed.
    case narrowed(selected: [String], proposed: [String])
}

/// Where a tool call stands: finished, or waiting for a person's answer to a card. Only the chat's executor answers
/// it, with what the person chose; the model never sees the card's token or approves its own card.
public enum AgentToolStep: Sendable {
    case finished(AgentToolOutput)
    /// `resume` carries on once the person approved `card`; it may ask again (a card the core proposed afresh).
    case confirm(ParleyConfirmation, resume: @Sendable (AgentApproval) async throws -> AgentToolStep)
}

public protocol AgentTool: Sendable {
    var descriptor: AgentToolDescriptor { get }
    /// A card to show before running, or nil to run straight away.
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation?
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput
    /// Starts the call: its result, or a card to answer first. By default the tool's own `confirmation`, then `run`
    /// (with only the ticked `message_ids` when a review card was narrowed). A contract tool asks the core instead.
    func start(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolStep
}

public extension AgentTool {
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? { nil }

    func start(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolStep {
        guard let card = await confirmation(for: arguments, context: context) else {
            return .finished(try await run(arguments, context: context))
        }
        return .confirm(card) { approval in
            var approved = arguments
            if case let .narrowed(selected, _) = approval, case var .object(fields) = arguments {
                fields["message_ids"] = .array(selected.map(AgentJSON.string))
                approved = .object(fields)
            }
            return .finished(try await run(approved, context: context))
        }
    }
}
