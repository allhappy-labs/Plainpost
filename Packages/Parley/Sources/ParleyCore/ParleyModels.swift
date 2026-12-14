import Foundation

public struct ParleyToolCall: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var name: String
    /// What the row says while it runs, e.g. "Searching mail". Hosts localize it.
    public var title: String
    public var argumentsJSON: String
    /// An SF Symbol for the step, e.g. "magnifyingglass".
    public var systemImage: String?
    /// What the row says once it worked, e.g. "Searched mail"; `title` when nil.
    public var doneTitle: String?
    /// What the row says when it failed, e.g. "Couldn't search mail"; "<title> failed" when nil.
    public var failedTitle: String?
    /// Host content the step's details show, e.g. the messages it read; nil shows the
    /// arguments alone. Transcripts saved before it existed decode with nil.
    public var detailBlock: ParleyBlock?
    public init(id: String, name: String, title: String, argumentsJSON: String,
                systemImage: String? = nil, doneTitle: String? = nil, failedTitle: String? = nil,
                detailBlock: ParleyBlock? = nil) {
        self.id = id; self.name = name; self.title = title; self.argumentsJSON = argumentsJSON
        self.systemImage = systemImage; self.doneTitle = doneTitle; self.failedTitle = failedTitle
        self.detailBlock = detailBlock
    }
}

public enum ParleyToolState: Sendable, Equatable, Codable, Hashable {
    case running
    case succeeded(summary: String, detail: String)
    /// It went wrong; `message` is the technical reason, for the row's details.
    case failed(message: String)
    /// The user stopped the turn or declined the step; `message` says which.
    case cancelled(message: String)
}

public struct ParleyConfirmation: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var title: String
    public var detail: String
    public var approveTitle: String
    public var cancelTitle: String
    public var isDestructive: Bool
    /// The messages the action covers, in order, for the host to show for review; nil for a
    /// plain card. Cards saved before it existed load as nil.
    public var reviewMessageIDs: [String]?
    /// A review card's title for a count of messages, so it follows the ticks; nil keeps `title`.
    public var countedTitle: ParleyCountedTitle?
    /// What the action covers as the host shows it (e.g. its messages as rows), drawn by the
    /// chat's block renderer above `detail`; nil for none. Cards saved before it existed load as nil.
    public var detailBlock: ParleyBlock?
    public init(id: String, title: String, detail: String, approveTitle: String, cancelTitle: String, isDestructive: Bool,
                reviewMessageIDs: [String]? = nil, detailBlock: ParleyBlock? = nil) {
        self.id = id; self.title = title; self.detail = detail
        self.approveTitle = approveTitle; self.cancelTitle = cancelTitle; self.isDestructive = isDestructive
        self.reviewMessageIDs = reviewMessageIDs; self.detailBlock = detailBlock
    }
}

/// A title for one message and for several, "%d" standing for how many.
public struct ParleyCountedTitle: Sendable, Equatable, Codable, Hashable {
    public var one: String
    public var other: String
    public init(one: String, other: String) { self.one = one; self.other = other }

    public func title(for count: Int) -> String {
        count == 1 ? one : other.replacingOccurrences(of: "%d", with: String(count))
    }
}

/// How many of a review card's messages are ticked, of how many still there.
public struct ParleyConfirmationSelection: Sendable, Equatable {
    public var selected: Int
    public var total: Int
    public init(selected: Int, total: Int) { self.selected = selected; self.total = total }
}

public enum ParleyConfirmationState: String, Sendable, Equatable, Codable, Hashable {
    case pending, approved, cancelled
}

/// Host-defined content, rendered by the host's block renderer and keyed by `kind`.
public struct ParleyBlock: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var kind: String
    public var payload: Data
    public init(id: String, kind: String, payload: Data) {
        self.id = id; self.kind = kind; self.payload = payload
    }
}

public struct ParleyUndo: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var label: String
    public var expiresAt: Date
    public init(id: String, label: String, expiresAt: Date) {
        self.id = id; self.label = label; self.expiresAt = expiresAt
    }
}

public enum ParleyUndoState: String, Sendable, Equatable, Codable, Hashable {
    case available, used, expired
}

public struct ParleyScope: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var title: String
    public var systemImage: String
    public init(id: String, title: String, systemImage: String) {
        self.id = id; self.title = title; self.systemImage = systemImage
    }
}

public struct ParleyAction: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var title: String
    public init(id: String, title: String) { self.id = id; self.title = title }
}

public struct ParleyError: Sendable, Equatable, Codable, Hashable {
    public var id: String
    public var title: String
    public var detail: String
    public var actions: [ParleyAction]
    public init(id: String, title: String, detail: String, actions: [ParleyAction] = []) {
        self.id = id; self.title = title; self.detail = detail; self.actions = actions
    }
}

public enum ParleyEvent: Sendable, Equatable {
    case userMessage(id: String, text: String)
    case textDelta(id: String, text: String)
    case toolStarted(ParleyToolCall)
    case toolFinished(id: String, state: ParleyToolState)
    /// Host content for a step's details, shown when the user expands its row.
    case toolDetail(id: String, block: ParleyBlock)
    case confirmationRequested(ParleyConfirmation)
    case confirmationResolved(id: String, approved: Bool)
    case block(ParleyBlock)
    case undoOffered(ParleyUndo)
    case undoResolved(id: String, state: ParleyUndoState)
    case scopeChanged(id: String, title: String)
    case turnFinished
    case failed(ParleyError)
}

public enum ParleyItem: Sendable, Equatable, Codable, Hashable, Identifiable {
    case user(id: String, text: String)
    case assistant(id: String, text: String, isStreaming: Bool)
    case tool(ParleyToolCall, state: ParleyToolState)
    case confirmation(ParleyConfirmation, state: ParleyConfirmationState)
    case block(ParleyBlock)
    case undo(ParleyUndo, state: ParleyUndoState)
    case scopeDivider(id: String, title: String)
    case error(ParleyError)

    public var id: String {
        switch self {
        case let .user(id, _), let .assistant(id, _, _), let .scopeDivider(id, _): id
        case let .tool(call, _): "tool:\(call.id)"
        case let .confirmation(confirmation, _): "confirmation:\(confirmation.id)"
        case let .block(block): "block:\(block.id)"
        case let .undo(undo, _): "undo:\(undo.id)"
        case let .error(error): "error:\(error.id)"
        }
    }
}
